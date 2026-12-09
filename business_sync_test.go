//go:build windows

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestBusinessSyncMovesRecordsMergesNewerCopiesAndKeepsDeletes(t *testing.T) {
	configureBillingTest(t)
	left := &businessStore{file: filepath.Join(t.TempDir(), "business", "business-ledger.json"), syncState: &businessSyncState{}}
	right := &businessStore{file: filepath.Join(t.TempDir(), "business", "business-ledger.json"), syncState: &businessSyncState{}}
	older := businessEntry{ID: "shared", Kind: "expense", Detail: "Old value", Version: 1}
	newer := older
	newer.Detail = "Corrected value"
	newer.Version = 3
	if err := left.save(businessLedger{
		Entries: []businessEntry{older, {ID: "left", Kind: "transfer", Version: 2}},
		Removed: map[string]int64{"deleted": 5},
	}); err != nil {
		t.Fatal(err)
	}
	if err := right.save(businessLedger{
		Entries:  []businessEntry{newer, {ID: "right", Kind: "asset", Version: 2}, {ID: "deleted", Kind: "expense", Version: 4}},
		Imported: true, ImportVersion: 4, Template: []byte("test template"),
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(right.businessPeer))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(endpoint.Host)
	if err != nil {
		t.Fatal(err)
	}
	uiPort, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	setBillingTestPCs(PC{ID: "peer", Name: "Peer", Address: "http://127.0.0.1:18991", UIPort: uiPort})
	check := left.runBusinessSync(false)
	if len(check.Peers) != 1 || check.Peers[0].MissingHere == 0 || check.Peers[0].MissingThere == 0 {
		t.Fatalf("check did not report both directions: %+v", check)
	}
	repaired := left.runBusinessSync(true)
	if repaired.Error != "" || len(repaired.Peers) != 1 || repaired.Peers[0].Error != "" || repaired.Peers[0].MissingHere != 0 || repaired.Peers[0].MissingThere != 0 || repaired.Peers[0].Different != 0 {
		t.Fatalf("repair failed: %+v", repaired)
	}
	for _, s := range []*businessStore{left, right} {
		ledger, err := s.load()
		items := businessItems(ledger)
		if err != nil || len(ledger.Entries) != 3 || items["shared"].Entry.Detail != "Corrected value" ||
			!items["deleted"].Deleted || !ledger.Imported || string(ledger.Template) != "test template" {
			t.Fatalf("unexpected synced ledger: %+v %v", ledger, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(s.file), "checksums.txt")); err != nil {
			t.Fatal(err)
		}
	}
	conflict := newer
	conflict.Detail = "Another value at the same revision"
	ledger, err := right.load()
	if err != nil {
		t.Fatal(err)
	}
	for i := range ledger.Entries {
		if ledger.Entries[i].ID == "shared" {
			ledger.Entries[i] = conflict
		}
	}
	if err := right.save(ledger); err != nil {
		t.Fatal(err)
	}
	status := left.runBusinessSync(true)
	if len(status.Peers) != 1 || len(status.Peers[0].Conflicts) != 1 || status.Peers[0].Conflicts[0] != "shared" {
		t.Fatalf("equal-version conflict was hidden: %+v", status)
	}
}

func TestBusinessFolderMigratesLegacyLedger(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "business-ledger.json")
	s := &businessStore{file: filepath.Join(dir, "business", "business-ledger.json"), legacy: legacy, syncState: &businessSyncState{}}
	if err := os.WriteFile(legacy, []byte(`{"imported":false,"entries":[{"id":"existing","kind":"expense","detail":"Kept"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	ledger, err := s.load()
	if err != nil || len(ledger.Entries) != 1 || ledger.Entries[0].ID != "existing" {
		t.Fatalf("migration lost records: %+v %v", ledger, err)
	}
	for _, path := range []string{s.file, filepath.Join(dir, "business", "checksums.txt"), legacy + ".migrated"} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
