//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const businessSyncPath = "/internal/api/business/sync"
const businessWorkbookRecord = "@workbook"

type businessSyncItem struct {
	ID       string         `json:"id"`
	Version  int64          `json:"version"`
	Entry    *businessEntry `json:"entry,omitempty"`
	Deleted  bool           `json:"deleted,omitempty"`
	Imported bool           `json:"imported,omitempty"`
	Template []byte         `json:"template,omitempty"`
}

type businessDigest struct {
	Version  int64  `json:"version"`
	Checksum string `json:"checksum"`
}

type businessInventory map[string]businessDigest

func businessImportID(fingerprint [32]byte, source string) string {
	return reconcileDigest(struct {
		Workbook [32]byte
		Source   string
	}{fingerprint, source})
}

func nextBusinessVersion(ledger businessLedger) int64 {
	last := ledger.ImportVersion
	for _, row := range ledger.Entries {
		last = max(last, row.Version)
	}
	for _, version := range ledger.Removed {
		last = max(last, version)
	}
	return max(time.Now().UnixNano(), last+1)
}

func businessItems(ledger businessLedger) map[string]businessSyncItem {
	result := make(map[string]businessSyncItem, len(ledger.Entries)+len(ledger.Removed)+1)
	for _, row := range ledger.Entries {
		if row.ID != "" {
			result[row.ID] = businessSyncItem{ID: row.ID, Version: row.Version, Entry: &row}
		}
	}
	for id, version := range ledger.Removed {
		if row, ok := result[id]; !ok || version >= row.Version {
			result[id] = businessSyncItem{ID: id, Version: version, Deleted: true}
		}
	}
	if ledger.ImportVersion != 0 || ledger.Imported || len(ledger.Template) > 0 {
		result[businessWorkbookRecord] = businessSyncItem{ID: businessWorkbookRecord, Version: ledger.ImportVersion, Imported: ledger.Imported, Template: ledger.Template}
	}
	return result
}

func businessInventoryOf(ledger businessLedger) businessInventory {
	result := businessInventory{}
	for id, item := range businessItems(ledger) {
		result[id] = businessDigest{item.Version, reconcileDigest(item)}
	}
	return result
}

func writeBusinessChecksums(dir string, inventory businessInventory) error {
	name := filepath.Join(dir, "checksums.txt")
	content, err := json.MarshalIndent(inventory, "", "  ")
	if err != nil {
		return err
	}
	if prior, err := os.ReadFile(name); err == nil && bytes.Equal(prior, content) {
		return nil
	}
	file, err := os.CreateTemp(dir, ".checksums-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(content)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), name)
}

func validBusinessItem(item businessSyncItem) bool {
	if item.ID == "" || len(item.ID) > 128 || item.Version < 0 {
		return false
	}
	if item.ID == businessWorkbookRecord {
		return item.Entry == nil && !item.Deleted && len(item.Template) <= 8<<20
	}
	if item.Deleted {
		return item.Entry == nil
	}
	return item.Entry != nil && item.Entry.ID == item.ID && item.Entry.Version == item.Version &&
		slices.Contains([]string{"expense", "asset", "transfer"}, item.Entry.Kind)
}

func (s *businessStore) mergeBusinessItems(items []businessSyncItem) error {
	for _, item := range items {
		if !validBusinessItem(item) {
			return errors.New("invalid business record in sync batch")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		return err
	}
	old := businessItems(ledger)
	positions := map[string]int{}
	for i, entry := range ledger.Entries {
		positions[entry.ID] = i
	}
	if ledger.Removed == nil {
		ledger.Removed = map[string]int64{}
	}
	updated := false
	for _, item := range items {
		if prior, ok := old[item.ID]; ok && prior.Version >= item.Version {
			continue
		}
		updated = true
		old[item.ID] = item
		if item.ID == businessWorkbookRecord {
			ledger.Imported, ledger.Template, ledger.ImportVersion = item.Imported, item.Template, item.Version
			continue
		}
		position, exists := positions[item.ID]
		if item.Deleted {
			ledger.Removed[item.ID] = item.Version
			if exists {
				ledger.Entries[position] = businessEntry{}
				delete(positions, item.ID)
			}
			continue
		}
		delete(ledger.Removed, item.ID)
		if exists {
			ledger.Entries[position] = *item.Entry
		} else {
			positions[item.ID] = len(ledger.Entries)
			ledger.Entries = append(ledger.Entries, *item.Entry)
		}
	}
	if !updated {
		return nil
	}
	ledger.Entries = slices.DeleteFunc(ledger.Entries, func(row businessEntry) bool { return row.ID == "" })
	return s.save(ledger)
}

type businessSyncRequest struct {
	IDs   []string           `json:"ids,omitempty"`
	Items []businessSyncItem `json:"items,omitempty"`
}

func (s *businessStore) businessInventory() (businessInventory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		return nil, err
	}
	inventory := businessInventoryOf(ledger)
	if s.syncState != nil {
		if err := writeBusinessChecksums(filepath.Dir(s.file), inventory); err != nil {
			logf("business-sync", "could not refresh checksums: %v", err)
		}
	}
	return inventory, nil
}

func (s *businessStore) getBusinessItems(ids []string) ([]businessSyncItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		return nil, err
	}
	items := businessItems(ledger)
	rows := make([]businessSyncItem, 0, len(ids))
	for _, id := range ids {
		if item, ok := items[id]; ok {
			rows = append(rows, item)
		}
	}
	return rows, nil
}

func (s *businessStore) businessPeer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		inventory, err := s.businessInventory()
		if err != nil {
			businessError(w, 500, err)
			return
		}
		writeJSON(w, 200, inventory)
	case http.MethodPost:
		var batch businessSyncRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&batch) != nil ||
			(len(batch.IDs) == 0) == (len(batch.Items) == 0) || len(batch.IDs) > 64 || len(batch.Items) > 64 {
			businessError(w, 400, errors.New("invalid business sync batch"))
			return
		}
		if len(batch.IDs) > 0 {
			rows, err := s.getBusinessItems(batch.IDs)
			if err != nil {
				businessError(w, 500, err)
				return
			}
			writeJSON(w, 200, rows)
			return
		}
		if err := s.mergeBusinessItems(batch.Items); err != nil {
			businessError(w, 400, err)
			return
		}
		writeJSON(w, 200, true)
	default:
		businessError(w, 405, errors.New("GET or POST required"))
	}
}

type businessPeerCheck struct {
	PC           string   `json:"pc"`
	MissingHere  int      `json:"missing_here"`
	MissingThere int      `json:"missing_there"`
	Different    int      `json:"different"`
	Conflicts    []string `json:"conflicts,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type businessSyncStatus struct {
	CheckedAt string              `json:"checked_at,omitempty"`
	Running   bool                `json:"running"`
	Error     string              `json:"error,omitempty"`
	Peers     []businessPeerCheck `json:"peers"`
}

type businessSyncState struct {
	sync.Mutex
	wake   chan struct{}
	status businessSyncStatus
}

func (s *businessStore) registerSync(mux *http.ServeMux) {
	mux.HandleFunc(businessSyncPath, s.businessPeer)
	mux.HandleFunc("/api/business/sync", s.businessSyncHandler)
}

func (s *businessStore) requestBusinessSync() {
	if s.syncState != nil {
		select {
		case s.syncState.wake <- struct{}{}:
		default:
		}
	}
}

func (s *businessStore) syncLoop() {
	s.startBusinessSync(true)
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.startBusinessSync(true)
		case <-s.syncState.wake:
			time.Sleep(3 * time.Second)
			select {
			case <-s.syncState.wake:
			default:
			}
			if !s.startBusinessSync(true) {
				time.Sleep(5 * time.Second)
				s.requestBusinessSync()
			}
		}
	}
}

func (s *businessStore) startBusinessSync(repair bool) bool {
	s.syncState.Lock()
	if s.syncState.status.Running {
		s.syncState.Unlock()
		return false
	}
	s.syncState.status.Running = true
	s.syncState.Unlock()
	go func() {
		status := s.runBusinessSync(repair)
		s.syncState.Lock()
		s.syncState.status = status
		s.syncState.Unlock()
	}()
	return true
}

func (s *businessStore) businessSyncHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		s.syncState.Lock()
		status := s.syncState.status
		s.syncState.Unlock()
		writeJSON(w, 200, status)
	case http.MethodPost:
		if !s.startBusinessSync(r.URL.Query().Get("repair") == "1") {
			businessError(w, 409, errors.New("Business sync is already running"))
			return
		}
		writeJSON(w, 202, true)
	default:
		businessError(w, 405, errors.New("GET or POST required"))
	}
}

var businessSyncClient = &http.Client{
	Timeout:       12 * time.Second,
	Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func businessPeerRequest(ctx context.Context, endpoint, method string, request *businessSyncRequest, result any) error {
	var reader io.Reader
	if request != nil {
		data, err := json.Marshal(request)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint+businessSyncPath, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := trafficHTTPClient(businessSyncClient, "Outbound HTTP").Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		if response.StatusCode == 404 {
			return errors.New("this PC does not support Business sync yet")
		}
		return fmt.Errorf("Business sync returned HTTP %d", response.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(result)
}

func businessUpdates(from, to businessInventory) []string {
	ids := make([]string, 0)
	for id, candidate := range from {
		prior, exists := to[id]
		if !exists || candidate.Version > prior.Version {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func businessBatches(ids []string, send func([]string) error) error {
	for len(ids) > 0 {
		n := min(64, len(ids))
		if template := slices.Index(ids[:n], businessWorkbookRecord); template >= 0 {
			n = max(1, template)
		}
		if err := send(ids[:n]); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

func compareBusinessInventories(name string, local, peer businessInventory) businessPeerCheck {
	check := businessPeerCheck{PC: name}
	for id, item := range peer {
		own, ok := local[id]
		switch {
		case !ok:
			check.MissingHere++
		case own.Checksum != item.Checksum:
			check.Different++
			if own.Version == item.Version {
				check.Conflicts = append(check.Conflicts, id)
			}
		}
	}
	for id := range local {
		if _, ok := peer[id]; !ok {
			check.MissingThere++
		}
	}
	slices.Sort(check.Conflicts)
	return check
}

func (s *businessStore) runBusinessSync(repair bool) businessSyncStatus {
	status := businessSyncStatus{Peers: []businessPeerCheck{}}
	local, err := s.businessInventory()
	if err != nil {
		return businessSyncStatus{CheckedAt: billingSyncTime(), Error: err.Error()}
	}
	type peer struct {
		name, endpoint string
		inventory      businessInventory
	}
	var peers []peer
	seen := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, pc := range store.list() {
		if localShutdownTarget(pc) {
			continue
		}
		endpoint, err := billingPeerEndpoint(pc, "")
		if err != nil || seen[endpoint] {
			continue
		}
		seen[endpoint] = true
		name := pc.Owner
		if name == "" {
			name = pc.Name
		}
		var inventory businessInventory
		if err := businessPeerRequest(ctx, endpoint, http.MethodGet, nil, &inventory); err != nil {
			status.Peers = append(status.Peers, businessPeerCheck{PC: name, Error: err.Error()})
			continue
		}
		peers = append(peers, peer{name, endpoint, inventory})
	}
	if repair {
		// Pull from all reachable peers before pushing the merged record set.
		for _, p := range peers {
			updates := businessUpdates(p.inventory, local)
			if len(updates) == 0 {
				continue
			}
			err := businessBatches(updates, func(ids []string) error {
				var items []businessSyncItem
				if err := businessPeerRequest(ctx, p.endpoint, http.MethodPost, &businessSyncRequest{IDs: ids}, &items); err != nil {
					return err
				}
				return s.mergeBusinessItems(items)
			})
			if err != nil {
				status.Error = strings.TrimSpace(status.Error + " " + p.name + ": " + err.Error())
			}
			local, err = s.businessInventory()
			if err != nil {
				return businessSyncStatus{CheckedAt: billingSyncTime(), Error: err.Error()}
			}
		}
	}
	for _, p := range peers {
		if repair {
			updates := businessUpdates(local, p.inventory)
			err := businessBatches(updates, func(ids []string) error {
				items, err := s.getBusinessItems(ids)
				if err != nil || len(items) == 0 {
					return err
				}
				var saved bool
				return businessPeerRequest(ctx, p.endpoint, http.MethodPost, &businessSyncRequest{Items: items}, &saved)
			})
			if err == nil && len(updates) > 0 {
				err = businessPeerRequest(ctx, p.endpoint, http.MethodGet, nil, &p.inventory)
			}
			if err != nil {
				status.Peers = append(status.Peers, businessPeerCheck{PC: p.name, Error: err.Error()})
				continue
			}
		}
		status.Peers = append(status.Peers, compareBusinessInventories(p.name, local, p.inventory))
	}
	status.CheckedAt = billingSyncTime()
	return status
}
