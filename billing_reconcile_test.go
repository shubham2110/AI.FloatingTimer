//go:build windows

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReconcileHashIgnoresRowOrderAndAcknowledgements(t *testing.T) {
	a := Session{ID: "a", CreatedAt: "2026-12-01T09:00:00+05:30", FinalAmount: 10}
	b := Session{ID: "b", CreatedAt: a.CreatedAt, FinalAmount: 20}
	original := reconcileDigest(reconcileRecords([]Session{a, b}))
	a.SyncedUpdatedAt = "local acknowledgement"
	if got := reconcileDigest(reconcileRecords([]Session{b, a})); got != original {
		t.Fatal("local ordering or acknowledgement changed the hash")
	}
	a.FinalAmount++
	if got := reconcileDigest(reconcileRecords([]Session{a, b})); got == original {
		t.Fatal("billing edit did not change the hash")
	}
}

func TestReconcileRecoveryRestoresMissingOpenRecords(t *testing.T) {
	configureBillingTest(t)
	old, err := billingStore.commitStart(Session{ID: "existing", DeviceID: "PC1", PCName: "PC1", Status: "closed", FinalAmount: 20}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	different := old
	different.FinalAmount = 99
	missing := old
	missing.ID = "missing"
	open := old
	open.ID, open.Status = "open", "open"
	records := []reconcileRecord{{Session: different}, {Session: missing}, {Session: open}}
	added, err := billingStore.repairMissingRecords(records)
	if err != nil || added != 2 {
		t.Fatalf("added=%d err=%v", added, err)
	}
	stored, err := billingStore.sessionByID(old.ID)
	if err != nil || stored.FinalAmount != 20 {
		t.Fatalf("existing record changed: %+v %v", stored, err)
	}
	if added, err = billingStore.repairMissingRecords(records); err != nil || added != 0 {
		t.Fatalf("repeat added=%d err=%v", added, err)
	}
}

func TestOfflineDecisionIsIdempotentAndChecksBaseVersion(t *testing.T) {
	configureBillingTest(t)
	old, err := billingStore.commitStart(Session{ID: "offline", DeviceID: "OtherPC", PCName: "OtherPC", Status: "open"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	closed := old
	closed.Status = "closed"
	closed.EndedAt = billingSyncTime()
	d := offlineBillDecision{Base: reconcileDigest(reconcileRecords([]Session{old})[0]), Record: reconcileRecords([]Session{closed})[0]}
	if err = applyOfflineDecision(d); err != nil {
		t.Fatal(err)
	}
	if err = applyOfflineDecision(d); err != nil {
		t.Fatal(err)
	}
	stale := d
	stale.Record.Session.Status = "removed"
	if err = applyOfflineDecision(stale); err == nil {
		t.Fatal("stale decision overwrote a finalized bill")
	}
	final, err := billingStore.sessionByID(old.ID)
	if err != nil || final.Status != "closed" {
		t.Fatalf("final=%+v error=%v", final, err)
	}
}

func TestDelayedDecisionOnlyTargetsOriginalOnBehalfSession(t *testing.T) {
	record := Session{ID: "original", DeviceID: "PC1", PCAddress: "http://192.168.1.1:18081/2"}
	link := billingSessionLink{Owner: "PC1", SessionID: "original", PCAddress: "http://192.168.1.2:18081/2"}
	if !decisionTargetsLink(record, link) {
		t.Fatal("second IP did not identify the same timer")
	}
	link.SessionID = "new"
	if decisionTargetsLink(record, link) {
		t.Fatal("delayed close selected a new session")
	}
	link.SessionID = "original"
	link.PCAddress = "http://192.168.1.2:18081/1"
	if decisionTargetsLink(record, link) {
		t.Fatal("delayed close selected the wrong on-behalf timer")
	}
	link.PCAddress = "http://192.168.1.2:18081/2"
	link.Owner = "PC3"
	if decisionTargetsLink(record, link) {
		t.Fatal("delayed close selected a different owner")
	}
}

func TestPeerRepairCombinesDistinctBillsWithoutOverwritingConflicts(t *testing.T) {
	configureBillingTest(t)
	now := time.Now().In(billingTimezone)
	local, err := billingStore.commitStart(Session{ID: "local-only", DeviceID: "Owner", PCName: "Owner", Status: "closed", FinalAmount: 20}, now)
	if err != nil {
		t.Fatal(err)
	}
	remote := local
	remote.ID = "remote-only"
	remote.FinalAmount = 30
	remote.Status = "open"
	conflict := local
	conflict.ID = "conflict"
	conflict.FinalAmount = 70
	if conflict, err = billingStore.commitStart(conflict, now); err != nil {
		t.Fatal(err)
	}
	conflict.FinalAmount = 71
	rows := reconcileRecords([]Session{remote, conflict})
	received := make(chan []reconcileRecord, 1)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "inventory"):
			inventory := reconcileInventory{"Owner/" + now.Format(time.DateOnly): {Hash: reconcileDigest(rows)}}
			if r.URL.Query().Get("summary") == "1" {
				writeJSON(w, 200, summarizeInventory(inventory))
				return
			}
			writeJSON(w, 200, inventory)
		case r.Method == http.MethodGet:
			writeJSON(w, 200, rows)
		case r.Method == http.MethodPost:
			var pushed []reconcileRecord
			if err := json.NewDecoder(r.Body).Decode(&pushed); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			received <- pushed
			writeJSON(w, 200, len(pushed))
		}
	}))
	defer peer.Close()
	u, _ := url.Parse(peer.URL)
	port, _ := strconv.Atoi(u.Port())
	setBillingTestPCs(PC{ID: "peer", Name: "Peer", Address: peer.URL, UIPort: port})
	if err = repairReachablePeers(false); err != nil {
		t.Fatal(err)
	}
	if _, err = billingStore.sessionByID(remote.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case pushed := <-received:
		for _, row := range pushed {
			if row.Session.ID == "conflict" {
				t.Fatal("disputed bill was sent")
			}
		}
	default:
		t.Fatal("peer received no repair")
	}
}

func TestBillStartRecreatesMissingBillingDirectory(t *testing.T) {
	root := configureBillingTest(t)
	billingStore.path = filepath.Join(root, "billing")
	if _, err := billingStore.sessions("", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(billingStore.path); err != nil {
		t.Fatal(err)
	}
	bill, err := billingStore.commitStart(Session{ID: "new", PCName: "PC2", Status: "open"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := billingStore.sessionByID(bill.ID); err != nil {
		t.Fatal(err)
	}
}

func TestIdenticalBillRecoversPaymentHistoryAndIncludesItOnWire(t *testing.T) {
	configureBillingTest(t)
	old, err := billingStore.commitStart(Session{ID: "payment-restore", DeviceID: "Owner", PCName: "Owner", Status: "closed", FinalAmount: 20, AmountPaid: 20}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rich := old
	rich.payments = []paymentRecord{{ID: "paid", Amount: 20, Timestamp: old.UpdatedAt, Status: "paid"}}
	data, err := json.Marshal(rich)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Session
	if err = json.Unmarshal(data, &decoded); err != nil || len(decoded.payments) != 1 {
		t.Fatalf("payment lost on wire: %v", err)
	}
	if count, err := billingStore.repairMissingRecords(reconcileRecords([]Session{decoded})); err != nil || count != 1 {
		t.Fatalf("repair count=%d error=%v", count, err)
	}
	saved, err := billingStore.sessionByID(old.ID)
	if err != nil || len(saved.payments) != 1 || saved.UpdatedAt != old.UpdatedAt || saved.FinalAmount != 20 {
		t.Fatalf("bill changed or history missing: %+v %v", saved, err)
	}
}

func TestExplicitConflictChoiceWorksWithEqualTimestamps(t *testing.T) {
	configureBillingTest(t)
	old, err := billingStore.commitStart(Session{ID: "equal-version", DeviceID: "Owner", PCName: "Owner", Status: "closed", FinalAmount: 20}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other := old
	other.FinalAmount = 25
	localHash := reconcileDigest(reconcileRecords([]Session{old})[0])
	peer := reconcileRecords([]Session{other})[0]
	if _, err := billingStore.resolveReconcileRecord(localHash, peer, "latest"); err == nil {
		t.Fatal("latest accepted tied timestamps")
	}
	chosen, err := billingStore.resolveReconcileRecord(localHash, peer, "peer")
	if err != nil || chosen.FinalAmount != 25 {
		t.Fatalf("choice not applied: %+v %v", chosen, err)
	}
}

func TestRepairReplacesStaleClosedCopyWithNewerOpenVersion(t *testing.T) {
	configureBillingTest(t)
	old, err := billingStore.commitStart(Session{ID: "reopened", DeviceID: "Owner", PCName: "Owner", Status: "closed", FinalAmount: 20}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	when, err := sessionTimestamp(old.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	newer := old
	newer.Status = "open"
	newer.UpdatedAt = when.Add(time.Second).Format(time.RFC3339Nano)
	if count, err := billingStore.repairMissingRecords(reconcileRecords([]Session{newer})); err != nil || count != 1 {
		t.Fatalf("count=%d error=%v", count, err)
	}
	current, err := billingStore.sessionByID(old.ID)
	if err != nil || current.Status != "open" {
		t.Fatalf("current=%+v error=%v", current, err)
	}
	if count, err := billingStore.repairMissingRecords(reconcileRecords([]Session{old})); err != nil || count != 0 {
		t.Fatalf("stale close applied: count=%d err=%v", count, err)
	}
}

func TestReconcileInventoryRespectsSelectedDayRange(t *testing.T) {
	configureBillingTest(t)
	now := time.Now().In(billingTimezone)
	for i, day := range []time.Time{now, now.AddDate(0, 0, -1), now.AddDate(0, 0, -6), now.AddDate(0, 0, -7)} {
		if _, err := billingStore.commitStart(Session{ID: strconv.Itoa(i), DeviceID: "PC1", PCName: "PC1", Status: "closed"}, day); err != nil {
			t.Fatal(err)
		}
	}
	for _, days := range []int{1, 2, 7} {
		inventory, err := billingStore.reconcileInventory(false, days)
		want := days
		if days == 7 {
			want = 3
		}
		if err != nil || len(inventory) != want {
			t.Fatalf("%d days: got %d files, want %d: %v", days, len(inventory), want, err)
		}
	}
}

func TestOfflineCloseAutomaticallyMarksBillPaidWithoutTimerRegistration(t *testing.T) {
	configureBillingTest(t)
	bill, err := billingStore.commitStart(Session{ID: "unregistered", DeviceID: "MissingPeer", PCName: "MissingPeer", PCAddress: "http://192.168.1.45:18081/2", Status: "open"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"ID": bill.ID, "Version": bill.UpdatedAt, "Action": "close", "Minutes": 10, "Amount": 50})
	response := httptest.NewRecorder()
	offlineDecisionHandler(response, httptest.NewRequest(http.MethodPost, "/api/billing/reconcile/offline", strings.NewReader(string(body))))
	if response.Code != 200 {
		t.Fatalf("close: %d %s", response.Code, response.Body.String())
	}
	paid, err := billingStore.sessionByID(bill.ID)
	if err != nil || paid.Status != "closed" || paid.AmountPaid != 50 {
		t.Fatalf("paid=%+v err=%v", paid, err)
	}
}

func TestInlinePaymentSaveWithoutBillingOwner(t *testing.T) {
	configureBillingTest(t)
	stamp := billingSyncTime()
	bill := Session{ID: "inline-offline", DeviceID: "MissingPeer", PCID: "gone", PCName: "MissingPeer", PCAddress: "http://192.168.1.40:18081", Status: "closed", FinalAmount: 100, Snacks: 20, StartedAt: stamp, CreatedAt: stamp, UpdatedAt: stamp}
	if err := billingStore.mergeSyncedSessions(bill.DeviceID, []Session{bill}); err != nil {
		t.Fatal(err)
	}
	saved, err := editBillForDashboard(context.Background(), bill.ID, billEdit{PCID: bill.PCID, Version: bill.UpdatedAt, PaymentOnly: true, ReconcileTotal: true, Paid: 80})
	if err != nil || saved.AmountPaid != 80 || saved.FinalAmount != 80 || saved.Snacks != 20 || saved.ManualPrice == nil || *saved.ManualPrice != 60 {
		t.Fatalf("saved=%+v error=%v", saved, err)
	}
	queued, err := offlineDecisions()
	if err != nil || len(queued) != 1 || !queued[0].PaymentOnly {
		t.Fatalf("queue count=%d error=%v", len(queued), err)
	}
	if err := applyOfflineDecision(queued[0]); err != nil {
		t.Fatal(err)
	}
}

func TestManualGamePriceAndSnacksArePaidOnClose(t *testing.T) {
	configureBillingTest(t)
	manual := 100
	bill, err := billingStore.commitStart(Session{ID: "manual-plus-snacks", PCName: "PC1", Status: "open", ManualPrice: &manual, FinalAmount: 100}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = billingStore.update(bill.ID, "snack", 0, 5); err != nil {
		t.Fatal(err)
	}
	paid, err := billingStore.update(bill.ID, "close", 0, 0)
	if err != nil || paid.FinalAmount != 105 || paid.AmountPaid != 105 || paid.Snacks != 5 {
		t.Fatalf("bill=%+v err=%v", paid, err)
	}
}

func TestReconcileInventoryMatchesAcrossBillingFolders(t *testing.T) {
	configureBillingTest(t)
	now := time.Now().In(billingTimezone)
	day := now.Format(time.DateOnly)
	first, err := billingStore.commitStart(Session{ID: "first", DeviceID: "PC4", PCName: "PC4", Status: "closed"}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := billingStore.commitStart(Session{ID: "second", DeviceID: "PC4", PCName: "PC4", Status: "closed"}, now)
	if err != nil {
		t.Fatal(err)
	}
	want, err := billingStore.reconcileInventory(false, 1)
	if err != nil {
		t.Fatal(err)
	}
	root := billingStore.path
	for path, rows := range map[string][]Session{
		filepath.Join(root, day+".csv"):     {first},
		billingPCDayPath(root, "PC-4", day): {second},
		billingPCDayPath(root, "PC4", day):  nil,
	} {
		if err := writeDay(path, day, rows); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		got, err := billingStore.reconcileInventory(false, 1)
		key := "PC4/" + day
		if err != nil || len(want) != 1 || len(got) != 1 || want[key].Hash == "" || got[key].Hash != want[key].Hash {
			t.Fatalf("same records should match despite their paths: got %v want %v: %v", got, want, err)
		}
	}
	if err := os.Remove(billingPCDayPath(root, "PC-4", day)); err != nil {
		t.Fatal(err)
	}
	got, err := billingStore.reconcileInventory(false, 1)
	if err != nil || got["PC4/"+day].Hash == want["PC4/"+day].Hash {
		t.Fatalf("a missing bill must still change the checksum: %v, %v", got, err)
	}
	if added, err := billingStore.repairMissingRecords(reconcileRecords([]Session{first, second})); err != nil || added != 1 {
		t.Fatalf("expected to repair one missing bill: %d, %v", added, err)
	}
	got, err = billingStore.reconcileInventory(false, 1)
	if err != nil || got["PC4/"+day].Hash != want["PC4/"+day].Hash {
		t.Fatalf("repaired bills should match: %v, %v", got, err)
	}
}

func TestReconcileRestoresHeaderOnlyBillingDay(t *testing.T) {
	configureBillingTest(t)
	now := time.Now().In(billingTimezone)
	day := now.Format(time.DateOnly)
	restore := func() {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/internal/api/billing/reconcile/records?empty_folder=PC-4&day="+day, nil)
		w := httptest.NewRecorder()
		reconcileDayHandler(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("restore returned %d: %s", w.Code, w.Body)
		}
	}
	restore()
	inventory, err := billingStore.reconcileInventory(false, 1)
	if err != nil || inventory["PC-4/"+day].Hash != emptyBillingDayHash {
		t.Fatalf("expected header-only CSV in inventory: %v, %v", inventory, err)
	}
	if _, err := billingStore.commitStart(Session{ID: "keep", DeviceID: "PC4", PCName: "PC-4", Status: "closed"}, now); err != nil {
		t.Fatal(err)
	}
	restore()
	rows, err := reconcileDayRecords(day)
	if err != nil || len(rows) != 1 || rows[0].Session.ID != "keep" {
		t.Fatalf("restore should preserve a populated CSV: %v, %v", rows, err)
	}
}
