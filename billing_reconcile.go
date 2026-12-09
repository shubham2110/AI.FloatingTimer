//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"

	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type reconcileRecord struct {
	Session  Session         `json:"session"`
	Payments []paymentRecord `json:"payments,omitempty"`
}

type reconcileDay struct {
	Modified int64  `json:"modified"`
	Size     int64  `json:"size"`
	Hash     string `json:"hash"`
}

type reconcileInventory map[string]reconcileDay

// Cached per physical CSV. An empty map represents a header-only file.
type reconcileFile struct {
	Modified int64             `json:"modified"`
	Size     int64             `json:"size"`
	Groups   map[string]string `json:"groups"`
}

func reconcileRecordFolder(record Session) string {
	return billingPCFolderName(record.PCName)
}

func reconcileDigest(v any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func reconcileRecords(sessions []Session) []reconcileRecord {
	out := make([]reconcileRecord, 0, len(sessions))
	for _, s := range sessions {
		s.SyncedUpdatedAt = ""
		payments := s.payments
		if len(payments) == 0 && s.ResumeMarker != nil {
			payments = []paymentRecord{*s.ResumeMarker}
		}
		s.payments = nil
		out = append(out, reconcileRecord{s, payments})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Session, out[j].Session
		if a.CreatedAt != b.CreatedAt {
			return a.CreatedAt < b.CreatedAt
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return reconcileDigest(out[i]) < reconcileDigest(out[j])
	})
	return out
}

var emptyBillingDayHash = reconcileDigest([]reconcileRecord{})

func (s *BillingStore) reconcileInventory(all bool, ranges ...int) (reconcileInventory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.require(); err != nil {
		return nil, err
	}
	result := reconcileInventory{}
	sources := map[string][]string{}
	cutoff := time.Now().In(billingTimezone).AddDate(0, 0, 1-reconcileDays(ranges)).Format(time.DateOnly)
	folders, err := s.readBillingDirectory()
	if err != nil {
		return nil, err
	}
	dirs := []string{"."}
	for _, f := range folders {
		if f.IsDir() {
			dirs = append(dirs, f.Name())
		}
	}
	for _, dir := range dirs {
		path := filepath.Join(s.path, dir)
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		cache := map[string]reconcileFile{}
		cachePath := filepath.Join(path, "checksums.txt")
		if data, e := os.ReadFile(cachePath); e == nil {
			_ = json.Unmarshal(data, &cache)
		}
		if cache == nil {
			cache = map[string]reconcileFile{}
		}
		changed := false
		for _, entry := range entries {
			day := strings.TrimSuffix(entry.Name(), ".csv")
			if entry.IsDir() || day == entry.Name() || !all && day < cutoff {
				continue
			}
			if _, e := time.Parse(time.DateOnly, day); e != nil {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			stamp := info.ModTime().UnixNano()
			item := cache[day]
			file := filepath.Join(path, entry.Name())
			if all || item.Groups == nil || item.Modified != stamp || item.Size != info.Size() {
				f := dailyLedger{}
				if err := f.readDay(file, day); err != nil {
					return nil, err
				}
				groups := map[string][]Session{}
				for _, row := range f.sessions {
					folder := reconcileRecordFolder(row)
					groups[folder] = append(groups[folder], row)
				}
				item = reconcileFile{Modified: stamp, Size: info.Size(), Groups: map[string]string{}}
				for folder, rows := range groups {
					item.Groups[folder] = reconcileDigest(reconcileRecords(rows))
				}
				changed = changed || item.Modified != cache[day].Modified || item.Size != cache[day].Size || !maps.Equal(item.Groups, cache[day].Groups) || cache[day].Groups == nil
				cache[day] = item
			}
			if len(item.Groups) == 0 {
				key := dir + "/" + day
				if _, exists := result[key]; !exists {
					result[key] = reconcileDay{Hash: emptyBillingDayHash}
				}
			}
			for folder, hash := range item.Groups {
				key := folder + "/" + day
				result[key] = reconcileDay{Hash: hash}
				sources[key] = append(sources[key], file)
			}
		}
		if changed {
			data, _ := json.MarshalIndent(cache, "", "  ")
			temp, err := os.CreateTemp(path, ".checksums-*")
			if err != nil {
				return nil, err
			}
			_, err = temp.Write(data)
			if closeErr := temp.Close(); err == nil {
				err = closeErr
			}
			if err == nil {
				err = os.Rename(temp.Name(), cachePath)
			}
			if err != nil {
				_ = os.Remove(temp.Name())
				return nil, err
			}
		}
	}
	// Legacy files can split one PC's day across multiple physical CSVs.
	for key, files := range sources {
		if len(files) == 1 {
			continue
		}
		folder, day, _ := strings.Cut(key, "/")
		ledger := dailyLedger{}
		for _, file := range files {
			if err := ledger.readDay(file, day); err != nil {
				return nil, err
			}
		}
		var rows []Session
		for _, row := range ledger.sessions {
			if reconcileRecordFolder(row) == folder {
				rows = append(rows, row)
			}
		}
		result[key] = reconcileDay{Hash: reconcileDigest(reconcileRecords(rows))}
	}
	return result, nil
}

type reconcileCheck struct {
	PCID      string   `json:"pc_id"`
	PC        string   `json:"pc"`
	Missing   []string `json:"missing,omitempty"`
	Different []string `json:"different,omitempty"`
	Error     string   `json:"error,omitempty"`
}

type reconcileStatus struct {
	Days       int              `json:"days"`
	Running    bool             `json:"running"`
	Error      string           `json:"error,omitempty"`
	CheckedAt  string           `json:"checked_at"`
	AllHistory bool             `json:"all_history"`
	Checks     []reconcileCheck `json:"checks"`
}

var reconciliation struct {
	sync.RWMutex
	status reconcileStatus
}
var reconcileRun sync.Mutex

func runReconcileCheck(all bool, repair bool, ranges ...int) (reconcileStatus, error) {
	if !reconcileRun.TryLock() {
		return reconcileStatus{}, nil
	}
	defer reconcileRun.Unlock()
	var repairErr error
	if repair {
		repairErr = repairReachablePeers(all, ranges...)
	}
	status, err := compareBillingRecords(all, ranges...)
	if err != nil {
		return status, err
	}
	reconciliation.Lock()
	if repairErr != nil {
		status.Error = repairErr.Error()
	}
	reconciliation.status = status
	reconciliation.Unlock()
	return status, repairErr
}
func compareBillingRecords(all bool, ranges ...int) (reconcileStatus, error) {
	local, err := billingStore.reconcileInventory(all, ranges...)
	if err != nil {
		return reconcileStatus{}, err
	}
	status := reconcileStatus{CheckedAt: billingSyncTime(), AllHistory: all, Days: reconcileDays(ranges)}
	seen := map[string]bool{}
	for _, pc := range store.list() {
		endpoint, err := billingPeerEndpoint(pc, "")
		if err != nil || seen[endpoint] || localConfigAddress(pc) {
			continue
		}
		seen[endpoint] = true
		check := reconcileCheck{PC: pc.Name, PCID: pc.ID}
		var peer reconcileInventory
		path := reconciliationInventoryPath(all, reconcileDays(ranges))
		if peer, err = comparePeerInventory(pc, path, local); err != nil {
			check.Error = err.Error()
		} else {
			for key, item := range peer {
				if own, ok := local[key]; !ok {
					check.Missing = append(check.Missing, "This PC: "+key)
				} else if own.Hash != item.Hash {
					check.Different = append(check.Different, key)
				}
			}
			for key := range local {
				if _, ok := peer[key]; !ok {
					check.Missing = append(check.Missing, pc.Name+": "+key)
				}
			}
			sort.Strings(check.Missing)
			sort.Strings(check.Different)
		}
		status.Checks = append(status.Checks, check)
	}
	return status, nil
}

func reconcileInventoryHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", 405)
		return
	}
	inventory, err := billingStore.reconcileInventory(r.URL.Query().Get("all") == "1", requestReconcileDays(r))
	if err != nil {
		writeBillingError(w, err)
		return
	}
	if r.URL.Query().Get("summary") == "1" {
		writeJSON(w, 200, summarizeInventory(inventory))
		return
	}
	writeJSON(w, 200, inventory)
}

func reconcileStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if !reconcileRun.TryLock() {
			http.Error(w, "A comparison is already running", 409)
			return
		}
		reconcileRun.Unlock()
		all := r.URL.Query().Get("all") == "1"
		repair := r.URL.Query().Get("repair") == "1"
		days := requestReconcileDays(r)
		go func() {
			if _, err := runReconcileCheck(all, repair, days); err != nil {
				reconciliation.Lock()
				reconciliation.status.Error = err.Error()
				reconciliation.Unlock()
				logf("billing-sync", "comparison failed: %v", err)
			} else if repair {
				if err := os.WriteFile(filepath.Join(billingStore.path, ".reconcile-enabled"), []byte("1"), 0600); err != nil {
					logf("billing-sync", "could not enable routine repairs: %v", err)
				}
			}
		}()
		writeJSON(w, 202, map[string]string{"status": "started"})
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "GET or POST required", 405)
		return
	}
	reconciliation.RLock()
	defer reconciliation.RUnlock()
	status := reconciliation.status
	if reconcileRun.TryLock() {
		reconcileRun.Unlock()
	} else {
		status.Running = true
	}
	writeJSON(w, 200, status)
}

func startReconciliationChecks() {
	for {
		propagateOfflineDecisions()
		if _, err := runReconcileCheck(false, routineRepairEnabled()); err != nil {
			logf("billing-sync", "comparison failed: %v", err)
		}
		time.Sleep(30 * time.Minute)
	}
}

func reconcileDayHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Query().Has("empty_folder") {
		folder := r.URL.Query().Get("empty_folder")
		day := r.URL.Query().Get("day")
		if !validEmptyBillingDay(folder, day) {
			http.Error(w, "invalid billing folder or day", http.StatusBadRequest)
			return
		}
		if err := billingStore.ensureEmptyBillingDay(folder, day); err != nil {
			writeBillingError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, 0)
		return
	}
	if r.Method == http.MethodPost {
		var rows []reconcileRecord
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&rows) != nil {
			http.Error(w, "invalid record batch", 400)
			return
		}
		count, err := billingStore.repairMissingRecords(rows)
		if err != nil {
			writeBillingError(w, err)
			return
		}
		writeJSON(w, 200, count)
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "GET required", 405)
		return
	}
	day := r.URL.Query().Get("day")
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		http.Error(w, "invalid day", 400)
		return
	}
	billingStore.mu.Lock()
	if err := billingStore.require(); err != nil {
		billingStore.mu.Unlock()
		writeBillingError(w, err)
		return
	}
	ledger, err := billingStore.readDayLocked(day)
	billingStore.mu.Unlock()
	if err != nil {
		writeBillingError(w, err)
		return
	}
	writeJSON(w, 200, reconcileRecords(ledger.sessions))
}

// Copy only missing sessions. Different versions remain visible for review.
func validEmptyBillingDay(folder, day string) bool {
	_, err := time.Parse(time.DateOnly, day)
	return err == nil && (folder == "." || (filepath.IsLocal(folder) && billingPCFolderName(folder) == folder))
}

func (s *BillingStore) ensureEmptyBillingDay(folder, day string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.require(); err != nil {
		return err
	}
	path := filepath.Join(s.path, folder, day+".csv")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeDay(path, day, nil)
}

func (s *BillingStore) repairMissingRecords(records []reconcileRecord) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.require(); err != nil {
		return 0, err
	}
	ledger, err := s.openLocked()
	if err != nil {
		return 0, err
	}
	seen := map[string]int{}
	openTimers := map[string]string{}
	timerKey := func(record Session) string {
		return strings.ToLower(record.DeviceID) + "|" + billingPath(record.PCAddress)
	}
	for i, record := range ledger.sessions {
		seen[record.ID] = i
		if record.Status == "open" {
			openTimers[timerKey(record)] = record.ID
		}
	}
	added := 0
	for _, item := range records {
		record := item.Session
		if record.ID == "" || record.DeviceID == "" {
			continue
		}
		index, exists := seen[record.ID]
		if exists {
			old := ledger.sessions[index]
			if old.DeviceID != record.DeviceID {
				continue
			}
			local := reconcileRecords([]Session{old})[0]
			if canRestorePaymentHistory(local, item) {
				old.payments = item.Payments
				if err := ledger.put(index, old); err != nil {
					return 0, err
				}
				added++
				continue
			}
			if compareBillUpdates(record, old) <= 0 {
				continue
			}
		} else {
			index = len(ledger.sessions)
		}
		if _, err := sessionTimestamp(record.UpdatedAt); err != nil {
			return 0, err
		}
		switch record.Status {
		case "open":
			key := timerKey(record)
			if other := openTimers[key]; other != "" && other != record.ID {
				continue
			}
			openTimers[key] = record.ID
		case "closed", "removed":
		default:
			continue
		}
		record.payments = item.Payments
		record.SyncedUpdatedAt = record.UpdatedAt
		if exists && ledger.sessions[index].Status == "open" && record.Status != "open" && openTimers[timerKey(ledger.sessions[index])] == record.ID {
			delete(openTimers, timerKey(ledger.sessions[index]))
		}
		oldDay := ""
		if exists {
			oldDay, _ = billingDay(ledger.sessions[index])
		}
		newDay, err := billingDay(record)
		if err != nil {
			return 0, err
		}
		if exists && oldDay != newDay {
			if err = s.saveBillEdit(ledger, index, record); err != nil {
				return 0, err
			}
		} else if err = ledger.put(index, record); err != nil {
			return 0, err
		}
		seen[record.ID] = index
		added++
	}
	if added == 0 {
		return 0, nil
	}
	if err := s.saveLocked(ledger); err != nil {
		return 0, err
	}
	return added, nil
}

type reconcileConflict struct {
	PC     string          `json:"pc"`
	Local  reconcileRecord `json:"local"`
	Remote reconcileRecord `json:"remote"`
}

func reconcileDayRecords(day string) ([]reconcileRecord, error) {
	billingStore.mu.Lock()
	defer billingStore.mu.Unlock()
	if err := billingStore.require(); err != nil {
		return nil, err
	}
	ledger, err := billingStore.readDayLocked(day)
	if err != nil {
		return nil, err
	}
	return reconcileRecords(ledger.sessions), nil
}

func resolveReconcileConflict(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	var req struct {
		Local, Remote string
		Choice        string
		ID            string
		PCID          string
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		http.Error(w, "invalid resolution", 400)
		return
	}
	pc, ok := store.find(req.PCID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	local, err := billingStore.sessionByID(req.ID)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	day, err := billingDay(local)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	var records []reconcileRecord
	if err = callBillingPeer(pc, http.MethodGet, "/internal/api/billing/reconcile/records?day="+day, nil, &records); err != nil {
		writeBillingError(w, err)
		return
	}
	for _, remote := range records {
		if remote.Session.ID != local.ID || remote.Session.DeviceID != local.DeviceID {
			continue
		}
		if reconcileDigest(remote) != req.Remote {
			break
		}
		updated, err := billingStore.resolveReconcileRecord(req.Local, remote, req.Choice)
		if err != nil {
			writeBillingError(w, err)
			return
		}
		go propagateOfflineDecisions()
		writeJSON(w, 200, updated)
		return
	}
	writeBillingError(w, apiError(409, errors.New("peer record changed; compare it again")))
}

func (s *BillingStore) resolveReconcileRecord(expected string, remote reconcileRecord, choice string) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.require(); err != nil {
		return Session{}, err
	}
	ledger, err := s.openLocked()
	if err != nil {
		return Session{}, err
	}
	for i, local := range ledger.sessions {
		if local.ID != remote.Session.ID || local.DeviceID != remote.Session.DeviceID {
			continue
		}
		if reconcileDigest(reconcileRecords([]Session{local})[0]) != expected {
			break
		}
		incoming := remote.Session
		if local.Status == "open" || incoming.Status == "open" {
			return Session{}, apiError(409, errors.New("close or resolve the active session before choosing a billing copy"))
		}
		switch choice {
		case "", "latest":
			a, ae := sessionTimestamp(local.UpdatedAt)
			b, be := sessionTimestamp(incoming.UpdatedAt)
			now := time.Now()
			if ae != nil || be != nil || a.Equal(b) || a.After(now.Add(time.Minute)) || b.After(now.Add(time.Minute)) || local.Status != "closed" || incoming.Status != "closed" {
				return Session{}, apiError(409, errors.New("choose This PC or Peer explicitly; the latest version cannot be selected safely"))
			}
			if b.After(a) {
				incoming.payments = remote.Payments
			} else {
				incoming = local
			}
		case "local":
			incoming = local
		case "peer":
			incoming.payments = remote.Payments
		default:
			return Session{}, apiError(400, errors.New("invalid conflict choice"))
		}
		chosen := reconcileRecords([]Session{incoming})[0]
		chosen.Session.UpdatedAt = billingSyncTime()
		decision := offlineBillDecision{Base: expected, AlternateBase: reconcileDigest(remote), Record: chosen}
		if err := saveOfflineDecision(decision); err != nil {
			return Session{}, err
		}
		incoming.UpdatedAt = chosen.Session.UpdatedAt
		incoming.SyncedUpdatedAt = ""
		if err := ledger.put(i, incoming); err != nil {
			return Session{}, err
		}
		return incoming, s.saveLocked(ledger)
	}
	return Session{}, apiError(409, errors.New("local bill changed; compare it again"))
}

func reconcileConflictsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", 405)
		return
	}
	day := r.URL.Query().Get("day")
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		http.Error(w, "invalid day", 400)
		return
	}
	pc, ok := store.find(r.URL.Query().Get("pc"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	local, err := reconcileDayRecords(day)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	var remote []reconcileRecord
	if err := callBillingPeer(pc, http.MethodGet, "/internal/api/billing/reconcile/records?day="+day, nil, &remote); err != nil {
		writeBillingError(w, err)
		return
	}
	byID := map[string]reconcileRecord{}
	for _, row := range local {
		byID[row.Session.DeviceID+"\x00"+row.Session.ID] = row
	}
	type difference struct {
		ID            string `json:"id"`
		Local, Remote string
		LocalSession  Session `json:"local"`
		RemoteSession Session `json:"remote"`
	}
	out := []difference{}
	for _, row := range remote {
		own, ok := byID[row.Session.DeviceID+"\x00"+row.Session.ID]
		if !ok {
			continue
		}
		a, b := reconcileDigest(own), reconcileDigest(row)
		if a != b {
			out = append(out, difference{row.Session.ID, a, b, withReconcilePayments(own), withReconcilePayments(row)})
		}
	}
	// Use distinct JSON field names for match hashes and displayed session fields.
	type response struct {
		ID, LocalHash, RemoteHash string
		Local, Remote             Session
	}
	result := make([]response, 0, len(out))
	for _, row := range out {
		result = append(result, response{row.ID, row.Local, row.Remote, row.LocalSession, row.RemoteSession})
	}
	writeJSON(w, 200, result)
}

func routineRepairEnabled() bool {
	_, err := os.Stat(filepath.Join(billingStore.path, ".reconcile-enabled"))
	return err == nil
}

// Build the day-by-day union before writing. Where peers disagree about a
// session, preserve every existing version and leave the discrepancy visible.
func repairReachablePeers(all bool, ranges ...int) error {
	local, err := billingStore.reconcileInventory(all, ranges...)
	if err != nil {
		return err
	}
	inventoryPath := reconciliationInventoryPath(all, reconcileDays(ranges))
	type participant struct {
		pc        PC
		inventory reconcileInventory
	}
	peers := []participant{}
	days := map[string]bool{}
	emptyDays := map[string]bool{}
	for key, item := range local {
		if item.Hash == emptyBillingDayHash {
			emptyDays[key] = true
		}
	}
	seen := map[string]bool{}
	for _, pc := range store.list() {
		endpoint, err := billingPeerEndpoint(pc, "")
		if err != nil || seen[endpoint] || localConfigAddress(pc) {
			continue
		}
		seen[endpoint] = true
		var inventory reconcileInventory
		if inventory, err = comparePeerInventory(pc, inventoryPath, local); err != nil {
			continue
		}
		peers = append(peers, participant{pc, inventory})
		for key, item := range inventory {
			if item.Hash == emptyBillingDayHash {
				emptyDays[key] = true
			}
		}
		for _, pair := range [][2]reconcileInventory{{local, inventory}, {inventory, local}} {
			for key, digest := range pair[0] {
				if digest.Hash != emptyBillingDayHash && pair[1][key].Hash != digest.Hash && len(key) >= 10 {
					day := key[len(key)-10:]
					if _, err := time.Parse(time.DateOnly, day); err == nil {
						days[day] = true
					}
				}
			}
		}
	}
	var repairErrors []error
	for day := range days {
		localRows, err := reconcileDayRecords(day)
		if err != nil {
			return err
		}
		copies := map[string]reconcileRecord{}
		disputed := map[string]bool{}
		add := func(rows []reconcileRecord) {
			for _, row := range rows {
				id := row.Session.ID
				if previous, ok := copies[id]; ok {
					if previous.Session.DeviceID != row.Session.DeviceID {
						disputed[id] = true
						continue
					}
					switch compareBillUpdates(row.Session, previous.Session) {
					case 1:
						delete(disputed, id)
					case -1:
						continue
					default:
						if reconcileDigest(previous) == reconcileDigest(row) {
							continue
						}
						switch {
						case canRestorePaymentHistory(previous, row):
						case canRestorePaymentHistory(row, previous):
							continue
						default:
							disputed[id] = true
							continue
						}
					}
				}
				copies[id] = row
			}
		}
		add(localRows)
		reachable := []PC{}
		path := "/internal/api/billing/reconcile/records?day=" + day
		for _, peer := range peers {
			var rows []reconcileRecord
			if err := callBillingPeer(peer.pc, http.MethodGet, path, nil, &rows); err != nil {
				repairErrors = append(repairErrors, err)
				continue
			}
			add(rows)
			reachable = append(reachable, peer.pc)
		}
		union := []reconcileRecord{}
		for id, row := range copies {
			if !disputed[id] {
				union = append(union, row)
			}
		}
		if len(union) == 0 {
			continue
		}
		if _, err := billingStore.repairMissingRecords(union); err != nil {
			repairErrors = append(repairErrors, err)
		}
		for _, pc := range reachable {
			for start := 0; start < len(union); start += 100 {
				var applied int
				if err := callBillingPeer(pc, http.MethodPost, path, union[start:min(start+100, len(union))], &applied); err != nil {
					repairErrors = append(repairErrors, err)
					break
				}
			}
		}
	}
	// Create header-only files after merging records, so real bills take precedence.
	for key := range emptyDays {
		folder, day, ok := strings.Cut(key, "/")
		if !ok || !validEmptyBillingDay(folder, day) {
			continue
		}
		if _, exists := local[key]; !exists {
			if err := billingStore.ensureEmptyBillingDay(folder, day); err != nil {
				repairErrors = append(repairErrors, err)
			}
		}
		path := "/internal/api/billing/reconcile/records?day=" + day + "&empty_folder=" + url.QueryEscape(folder)
		for _, peer := range peers {
			if _, exists := peer.inventory[key]; exists {
				continue
			}
			var applied int
			if err := callBillingPeer(peer.pc, http.MethodPost, path, nil, &applied); err != nil {
				repairErrors = append(repairErrors, err)
			}
		}
	}
	return errors.Join(repairErrors...)
}

func summarizeInventory(inventory reconcileInventory) map[string]string {
	folders := map[string]map[string]string{}
	for key, digest := range inventory {
		folder, day, ok := strings.Cut(key, "/")
		if !ok {
			continue
		}
		if folders[folder] == nil {
			folders[folder] = map[string]string{}
		}
		folders[folder][day] = digest.Hash
	}
	result := map[string]string{}
	for folder, days := range folders {
		result[folder] = reconcileDigest(days)
	}
	return result
}
func comparePeerInventory(pc PC, path string, local reconcileInventory) (reconcileInventory, error) {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	var summary map[string]string
	if err := callBillingPeer(pc, http.MethodGet, path+separator+"summary=1", nil, &summary); err != nil {
		return nil, err
	}
	if maps.Equal(summary, summarizeInventory(local)) {
		return local, nil
	}
	var inventory reconcileInventory
	err := callBillingPeer(pc, http.MethodGet, path, nil, &inventory)
	return inventory, err
}

func canRestorePaymentHistory(local, remote reconcileRecord) bool {
	return len(local.Payments) == 0 && len(remote.Payments) > 0 &&
		reconcileDigest(local.Session) == reconcileDigest(remote.Session)
}

func withReconcilePayments(row reconcileRecord) Session {
	bill := row.Session
	bill.payments = row.Payments
	return bill
}

func compareBillUpdates(a, b Session) int {
	left, e1 := sessionTimestamp(a.UpdatedAt)
	right, e2 := sessionTimestamp(b.UpdatedAt)
	if e1 != nil || e2 != nil {
		return 0
	}
	return left.Compare(right)
}

func reconcileDays(ranges []int) int {
	if len(ranges) > 0 {
		switch ranges[0] {
		case 1, 2, 7, 60:
			return ranges[0]
		}
	}
	return 60
}
func requestReconcileDays(r *http.Request) int {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	return reconcileDays([]int{days})
}
func reconciliationInventoryPath(all bool, days int) string {
	if all {
		return "/internal/api/billing/reconcile/inventory?all=1"
	}
	return "/internal/api/billing/reconcile/inventory?days=" + strconv.Itoa(days)
}
