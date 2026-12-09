//go:build windows

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type businessEntry struct {
	ID       string `json:"id,omitempty"`
	Kind     string `json:"kind"`
	Date     string `json:"date"`
	Detail   string `json:"detail"`
	Category string `json:"category,omitempty"`
	Class    string `json:"class,omitempty"`
	PaidBy   string `json:"paid_by,omitempty"`
	To       string `json:"to,omitempty"`
	Shared   bool   `json:"shared,omitempty"`
	Amount   int64  `json:"amount_paise"`
	AssetID  string `json:"asset_id,omitempty"`
	Location string `json:"location,omitempty"`
	Source   string `json:"source,omitempty"`
	Version  int64  `json:"sync_version,string,omitempty"`
}

type businessLedger struct {
	Imported      bool             `json:"imported"`
	Entries       []businessEntry  `json:"entries"`
	Template      []byte           `json:"template,omitempty"`
	ImportVersion int64            `json:"import_version,omitempty"`
	Removed       map[string]int64 `json:"removed,omitempty"`
}

type businessStore struct {
	mu        sync.Mutex
	file      string
	legacy    string
	syncState *businessSyncState
}

func registerBusiness(mux *http.ServeMux) {
	s := &businessStore{
		file:      appDataPath(filepath.Join("business", "business-ledger.json")),
		legacy:    appDataPath("business-ledger.json"),
		syncState: &businessSyncState{wake: make(chan struct{}, 1)},
	}
	if err := os.MkdirAll(filepath.Dir(s.file), 0755); err != nil {
		logf("business", "could not create business folder: %v", err)
	}
	s.registerSync(mux)
	go s.syncLoop()
	mux.HandleFunc("GET /api/business", s.overview)
	mux.HandleFunc("DELETE /api/business", s.reset)
	mux.HandleFunc("POST /api/business/entry", s.entry)
	mux.HandleFunc("GET /api/business/records", s.records)
	mux.HandleFunc("POST /api/business/classify", s.classify)
	mux.HandleFunc("POST /api/business/import", s.importWorkbook)
	mux.HandleFunc("POST /api/business/export.xlsx", s.exportWorkbook)
}

func (s *businessStore) load() (businessLedger, error) {
	var result businessLedger
	data, err := os.ReadFile(s.file)
	migrating := errors.Is(err, os.ErrNotExist) && s.legacy != ""
	if migrating {
		data, err = os.ReadFile(s.legacy)
	}
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if err = json.Unmarshal(data, &result); err != nil {
		return result, err
	}
	if migrating {
		fingerprint := sha256.Sum256(result.Template)
		for i := range result.Entries {
			if result.Entries[i].Source != "" && len(result.Template) > 0 {
				result.Entries[i].ID = businessImportID(fingerprint, result.Entries[i].Source)
			}
		}
		if err := s.save(result); err != nil {
			return result, err
		}
		if err := os.Rename(s.legacy, s.legacy+".migrated"); err != nil {
			logf("business", "legacy ledger retained after migration: %v", err)
		}
	}
	return result, nil
}

func (s *businessStore) save(ledger businessLedger) error {
	if err := os.MkdirAll(filepath.Dir(s.file), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(s.file), ".business-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(ledger)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), s.file); err != nil {
		return err
	}
	if s.syncState != nil {
		if err := writeBusinessChecksums(filepath.Dir(s.file), businessInventoryOf(ledger)); err != nil {
			logf("business-sync", "could not save checksums: %v", err)
		}
	}
	return nil
}

func businessError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *businessStore) importWorkbook(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		businessError(w, 400, errors.New("could not read the workbook (maximum 8 MB)"))
		return
	}
	result, err := importBusinessWorkbook(data, time.Now().In(billingTimezone).Format(time.DateOnly))
	if err != nil {
		businessError(w, 400, err)
		return
	}
	if r.URL.Query().Get("commit") != "1" {
		writeJSON(w, 200, map[string]any{"preview": result, "revision": reconcileDigest(result)})
		return
	}
	if r.URL.Query().Get("revision") != reconcileDigest(result) {
		businessError(w, 409, errors.New("the workbook changed; preview it again"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	if ledger.Imported {
		businessError(w, 409, errors.New("this business ledger has already been initialized from Excel"))
		return
	}
	version := nextBusinessVersion(ledger)
	fingerprint := sha256.Sum256(data)
	knownIDs := make(map[string]bool, len(ledger.Entries))
	for _, entry := range ledger.Entries {
		knownIDs[entry.ID] = true
	}
	for _, e := range result.Entries {
		e.ID = businessImportID(fingerprint, e.Source)
		if knownIDs[e.ID] {
			continue
		}
		e.Version = version
		delete(ledger.Removed, e.ID)
		ledger.Entries = append(ledger.Entries, e)
	}
	ledger.Imported = true
	ledger.Template = data
	ledger.ImportVersion = version
	if err := s.save(ledger); err != nil {
		businessError(w, 500, err)
		return
	}
	s.requestBusinessSync()
	writeJSON(w, 201, map[string]int{"imported": len(result.Entries)})
}

func (s *businessStore) reset(w http.ResponseWriter, r *http.Request) {
	var confirmation struct {
		Revision string `json:"revision"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&confirmation); err != nil {
		businessError(w, 400, errors.New("confirm the business ledger reset"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	if confirmation.Revision != reconcileDigest(ledger) {
		businessError(w, 409, errors.New("business records changed; refresh and review before clearing them"))
		return
	}
	removed := ledger.Removed
	if removed == nil {
		removed = map[string]int64{}
	}
	version := nextBusinessVersion(ledger)
	for _, entry := range ledger.Entries {
		removed[entry.ID] = version
	}
	if err := s.save(businessLedger{Removed: removed, ImportVersion: version}); err != nil {
		businessError(w, 500, err)
		return
	}
	s.requestBusinessSync()
	writeJSON(w, 200, map[string]int{"removed": len(ledger.Entries)})
}

func (s *businessStore) entry(w http.ResponseWriter, r *http.Request) {
	var e businessEntry
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&e) != nil {
		businessError(w, 400, errors.New("invalid business entry"))
		return
	}
	e.Detail = strings.TrimSpace(e.Detail)
	e.PaidBy = strings.TrimSpace(e.PaidBy)
	e.To = strings.TrimSpace(e.To)
	if e.Detail == "" || len(e.Detail) > 500 || e.Amount < -1000000000000 || e.Amount > 1000000000000 {
		businessError(w, 400, errors.New("enter a description and a valid amount"))
		return
	}
	if e.Date != "" {
		if _, err := billingDateStart(e.Date); err != nil {
			businessError(w, 400, err)
			return
		}
	}
	switch e.Kind {
	case "expense":
		if e.Amount == 0 || e.PaidBy == "" || !slices.Contains([]string{"operating", "investment", "review"}, e.Class) {
			businessError(w, 400, errors.New("enter the amount, payer and expense classification"))
			return
		}
	case "transfer":
		if e.Amount <= 0 || e.PaidBy == "" || e.To == "" || strings.EqualFold(e.PaidBy, e.To) {
			businessError(w, 400, errors.New("enter a positive transfer between two different partners"))
			return
		}
		e.Class = ""
		e.Shared = false
	case "asset":
		if e.Amount < 0 {
			businessError(w, 400, errors.New("asset value cannot be negative"))
			return
		}
		e.Class = ""
		e.Shared = false
	default:
		businessError(w, 400, errors.New("unknown type of business entry"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	expectedVersion := e.Version
	e.Version = nextBusinessVersion(ledger)
	if e.ID == "" {
		if e.Date == "" && e.Kind != "asset" {
			businessError(w, 400, errors.New("enter the date"))
			return
		}
		e.ID = rand.Text()
		e.Source = ""
		ledger.Entries = append(ledger.Entries, e)
	} else {
		index := slices.IndexFunc(ledger.Entries, func(row businessEntry) bool { return row.ID == e.ID })
		if index < 0 {
			businessError(w, 404, errors.New("entry not found"))
			return
		}
		if ledger.Entries[index].Version != expectedVersion {
			businessError(w, 409, errors.New("this record changed; refresh and reopen it before saving"))
			return
		}
		e.Source = ledger.Entries[index].Source
		ledger.Entries[index] = e
	}
	if err := s.save(ledger); err != nil {
		businessError(w, 500, err)
		return
	}
	s.requestBusinessSync()
	writeJSON(w, 200, e)
}

type businessTotals struct {
	Collected     int64                             `json:"collected"`
	Operating     int64                             `json:"operating"`
	Surplus       int64                             `json:"surplus"`
	Investment    int64                             `json:"investment"`
	Review        int                               `json:"review"`
	Undated       int                               `json:"undated"`
	Partners      map[string]businessPartnerFunding `json:"partners"`
	SharedFunding int64                             `json:"shared_funding"`
	TotalFunding  int64                             `json:"total_funding"`
}

func calculateBusiness(ledger businessLedger, cache billingAnalyticsByDay, through string) businessTotals {
	totals := businessTotals{Partners: map[string]businessPartnerFunding{}}
	for day, groups := range cache {
		if day > through {
			continue
		}
		for _, group := range groups {
			totals.Collected += int64(group.Totals.CollectedAmount) * 100
		}
	}
	for _, e := range ledger.Entries {
		if e.Kind == "asset" || e.Date > through {
			continue
		}
		recordPartnerFunding(totals.Partners, e)
		if e.Kind == "transfer" {
			continue
		}
		if e.Class == "review" {
			totals.Review++
		}
		if e.Date == "" {
			totals.Undated++
		}
		switch e.Class {
		case "investment":
			totals.Investment += e.Amount
		case "operating":
			totals.Operating += e.Amount
		}
	}
	for _, partner := range totals.Partners {
		totals.SharedFunding += partner.Shared
		totals.TotalFunding += partner.Shared + partner.Private + partner.Sent - partner.Received
	}
	totals.Surplus = totals.Collected - totals.Operating
	return totals
}

func (s *businessStore) overview(w http.ResponseWriter, r *http.Request) {
	through := time.Now().In(billingTimezone).Format(time.DateOnly)
	s.mu.Lock()
	ledger, err := s.load()
	s.mu.Unlock()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	var cache billingAnalyticsByDay
	billingStatus := ""
	if appConfig.Billing.Enabled {
		cache, err = billingStore.cachedDailyAnalytics(billingDayRange{first: "0001-01-01", last: through})
		if err != nil {
			billingStatus = fmt.Sprintf("Collections unavailable: %v", err)
		}
	} else {
		billingStatus = "Billing is disabled on this dashboard."
	}
	writeJSON(w, 200, map[string]any{"entry_count": len(ledger.Entries), "imported": ledger.Imported, "totals": calculateBusiness(ledger, cache, through), "billing_status": billingStatus, "revision": reconcileDigest(ledger), "has_template": len(ledger.Template) > 0})
}
