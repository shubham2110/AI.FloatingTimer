//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type offlineBillDecision struct {
	PaymentOnly   bool            `json:"payment_only,omitempty"`
	AlternateBase string          `json:"alternate_base,omitempty"`
	Base          string          `json:"base"`
	Record        reconcileRecord `json:"record"`
}

func offlineDecisionDir() string { return filepath.Join(billingStore.path, ".offline-decisions") }

func saveOfflineDecision(d offlineBillDecision) error {
	path := offlineDecisionDir()
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	name := filepath.Join(path, reconcileDigest(d)+".json")
	if _, err := os.Stat(name); err == nil {
		return nil
	}
	f, err := os.CreateTemp(path, ".decision-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if c := f.Close(); err == nil {
		err = c
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}

func offlineDecisions() ([]offlineBillDecision, error) {
	entries, err := os.ReadDir(offlineDecisionDir())
	if errors.Is(err, os.ErrNotExist) {
		return []offlineBillDecision{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []offlineBillDecision{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(offlineDecisionDir(), entry.Name()))
		if err != nil {
			return nil, err
		}
		var item offlineBillDecision
		if err = json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func applyOfflineDecision(d offlineBillDecision) error {
	incoming := d.Record.Session
	if incoming.ID == "" || incoming.DeviceID == "" || d.Base == "" || incoming.Status != "removed" && incoming.Status != "closed" && !(d.PaymentOnly && incoming.Status == "open") {
		return errors.New("invalid billing decision")
	}
	billingStartMu.Lock()
	defer billingStartMu.Unlock()
	billingCloseMu.Lock()
	defer billingCloseMu.Unlock()
	billingStore.mu.Lock()
	defer billingStore.mu.Unlock()
	if err := billingStore.require(); err != nil {
		return err
	}
	ledger, err := billingStore.openLocked()
	if err != nil {
		return err
	}
	index := len(ledger.sessions)
	alreadySaved := false
	for i, old := range ledger.sessions {
		if old.ID != incoming.ID {
			continue
		}
		if old.DeviceID != incoming.DeviceID {
			return errors.New("session owner changed")
		}
		oldHash := reconcileDigest(reconcileRecords([]Session{old})[0])
		if oldHash == reconcileDigest(d.Record) {
			alreadySaved = true
			break
		}
		if oldHash != d.Base && oldHash != d.AlternateBase &&
			!(d.PaymentOnly && old.Status == incoming.Status && compareBillUpdates(incoming, old) > 0) {
			return errors.New("offline decision conflicts with a newer bill")
		}
		index = i
		break
	}
	if !alreadySaved {
		incoming.payments = d.Record.Payments
		incoming.SyncedUpdatedAt = incoming.UpdatedAt
		if err := ledger.put(index, incoming); err != nil {
			return err
		}
		if err := billingStore.saveLocked(ledger); err != nil {
			return err
		}
	}
	if d.PaymentOnly {
		return nil
	}
	if pc, ok := ownedBillingTimer(&billingTarget{Owner: incoming.DeviceID, Path: billingPath(incoming.PCAddress)}); ok {
		address := billingControlAddress(pc)
		link, linked := billingSessionLinkForEndpoint(pc.Address)
		if linked && decisionTargetsLink(incoming, link) {
			if err := timerAction(address, resetForBilling, 0); err != nil {
				return err
			}
			if err := updateBillingSessionLink(pc, incoming.ID, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func offlineDecisionHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items, err := offlineDecisions()
		if err != nil {
			writeBillingError(w, err)
			return
		}
		writeJSON(w, 200, items)
	case http.MethodPost:
		var q struct {
			ID, Version, Action string
			Minutes, Amount     int
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q) != nil {
			http.Error(w, "invalid decision", 400)
			return
		}
		old, err := billingStore.sessionByID(q.ID)
		if err != nil {
			writeBillingError(w, err)
			return
		}
		if old.UpdatedAt != q.Version || old.Status == "removed" {
			writeBillingError(w, apiError(409, errors.New("bill changed; refresh first")))
			return
		}
		if pc, ok := routeForSession(old); ok {
			if _, err := getTimerStatus(billingControlAddress(pc)); err == nil {
				writeBillingError(w, errors.New("timer is reachable; use normal Close or Remove"))
				return
			}
		}

		revised, err := closeOrRemoveOfflineBill(old, q.Action, q.Minutes, q.Amount)
		if err != nil {
			writeBillingError(w, err)
			return
		}
		go propagateOfflineDecisions()
		writeJSON(w, 200, revised)
	default:
		http.Error(w, "GET or POST required", 405)
	}
}

func closeOrRemoveOfflineBill(old Session, action string, minutes, amount int) (Session, error) {
	revised := old
	revised.UpdatedAt = billingSyncTime()
	switch action {
	case "delete":
		revised.Status = "removed"
	case "close":
		if old.Status != "open" || minutes < 0 || minutes > 525600 || amount < old.Snacks || amount > 9999999 {
			return Session{}, apiError(400, errors.New("invalid final time or amount"))
		}
		revised.Status = "closed"
		revised.EndedAt = time.Now().In(billingTimezone).Format(time.RFC3339Nano)
		revised.ActualDurationSeconds = minutes * 60
		revised.TimeCorrected = true
		revised.FinalAmount = amount
		game := amount - old.Snacks
		revised.ManualPrice = &game
		revised.PaymentStatus = "unpaid"
		if revised.AmountPaid >= amount {
			revised.PaymentStatus = "paid"
		} else if revised.AmountPaid > 0 {
			revised.PaymentStatus = "partial"
		}
		revised.payments = append([]paymentRecord(nil), old.payments...)
		revised.markFinalBillPaidOnClose(revised.UpdatedAt)
	default:
		return Session{}, apiError(400, errors.New("invalid decision"))
	}
	d := offlineBillDecision{Base: reconcileDigest(reconcileRecords([]Session{old})[0]), Record: reconcileRecords([]Session{revised})[0]}
	if err := saveOfflineDecision(d); err != nil {
		return Session{}, err
	}
	if err := applyOfflineDecision(d); err != nil {
		return Session{}, err
	}
	return revised, nil
}

var offlineReplication sync.Mutex

func receiveOfflineDecisions(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		offlineDecisionHandler(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "GET or POST required", 405)
		return
	}
	var item offlineBillDecision
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&item) != nil {
		http.Error(w, "invalid decision", 400)
		return
	}
	if err := applyOfflineDecision(item); err != nil {
		writeBillingError(w, err)
		return
	}
	if err := saveOfflineDecision(item); err != nil {
		writeBillingError(w, err)
		return
	}
	writeJSON(w, 200, true)
}

func propagateOfflineDecisions() {
	if !offlineReplication.TryLock() {
		return
	}
	defer offlineReplication.Unlock()
	local, err := offlineDecisions()
	if err != nil {
		logf("billing-sync", "could not read queued decisions: %v", err)
		return
	}
	for _, item := range local {
		if err := applyOfflineDecision(item); err != nil {
			logf("billing-sync", "local decision pending: %v", err)
		}
	}
	seen := map[string]bool{}
	for _, pc := range store.list() {
		endpoint, err := billingPeerEndpoint(pc, "")
		if err != nil || seen[endpoint] || localConfigAddress(pc) {
			continue
		}
		seen[endpoint] = true
		const path = "/internal/api/billing/reconcile/decisions"
		var items []offlineBillDecision
		if err := callBillingPeer(pc, http.MethodGet, path, nil, &items); err != nil {
			continue
		}
		known := map[string]bool{}
		for _, item := range items {
			known[reconcileDigest(item)] = true
			if err := applyOfflineDecision(item); err != nil {
				logf("billing-sync", "peer decision conflicts: %v", err)
				continue
			}
			if err := saveOfflineDecision(item); err != nil {
				logf("billing-sync", "could not persist peer decision: %v", err)
			}
		}
		for _, item := range local {
			if known[reconcileDigest(item)] {
				continue
			}
			var accepted bool
			if err := callBillingPeer(pc, http.MethodPost, path, item, &accepted); err != nil {
				logf("billing-sync", "decision not acknowledged: %v", err)
			}
		}
	}
}

func decisionTargetsLink(record Session, link billingSessionLink) bool {
	return record.ID != "" && record.ID == link.SessionID && strings.EqualFold(record.DeviceID, link.Owner) && billingPath(record.PCAddress) == billingPath(link.PCAddress)
}

func recordOfflinePayment(old Session, amount int) (Session, error) {
	if old.Status != "open" && old.Status != "closed" {
		return Session{}, errors.New("bill cannot be paid in its current status")
	}
	revised := old
	revised.payments = append([]paymentRecord(nil), old.payments...)
	revised.UpdatedAt = billingSyncTime()
	if err := revised.recordPayment(amount, revised.UpdatedAt); err != nil {
		return Session{}, err
	}
	decision := offlineBillDecision{PaymentOnly: true, Base: reconcileDigest(reconcileRecords([]Session{old})[0]), Record: reconcileRecords([]Session{revised})[0]}
	if err := saveOfflineDecision(decision); err != nil {
		return Session{}, err
	}
	if err := applyOfflineDecision(decision); err != nil {
		return Session{}, err
	}
	go propagateOfflineDecisions()
	return revised, nil
}
