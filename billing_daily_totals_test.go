//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDailyTotalsCacheOldEditsSyncAndRebuild(t *testing.T) {
	configureBillingTest(t)
	start, err := billingDateStart("2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	end := start.AddDate(0, 0, 1)
	scope := billingDaysBetween(start, end)
	row, err := billingStore.commitStart(Session{
		ID: "old-bill", PCID: "pc-1", PCName: "PC1", CustomerName: "Alex",
		Category: "PC Pro", Status: "closed", FinalAmount: 100,
	}, start)
	if err != nil {
		t.Fatal(err)
	}
	readTotals := func(want int) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(billingStore.path, "daily-totals.json"))
		if err != nil {
			t.Fatal(err)
		}
		var saved dailyTotalsCache
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join("PC1", scope.first+".csv")
		groups := saved.Files[key].Groups
		if len(groups) != 1 || groups[0].Totals.CollectedAmount != want ||
			groups[0].Category != "PC Pro" || groups[0].PCID != "pc-1" {
			t.Fatalf("expected saved collection %d with its dimensions, got %+v", want, groups)
		}
	}
	readTotals(0)
	if _, err := billingStore.update(row.ID, "pay", 0, 100); err != nil {
		t.Fatal(err)
	}
	readTotals(100)

	synced, err := billingStore.sessionByID(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	synced.UpdatedAt = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
	synced.AmountPaid = 140
	synced.FinalAmount = 140
	synced.payments = nil
	if applied, err := billingStore.repairMissingRecords(reconcileRecords([]Session{synced})); err != nil || applied != 1 {
		t.Fatalf("repair did not apply newer bill: %d, %v", applied, err)
	}
	readTotals(140)

	cachePath := filepath.Join(billingStore.path, "daily-totals.json")
	if err := os.WriteFile(cachePath, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted := &BillingStore{enabled: true, path: billingStore.path}
	cache, choices, pcs, err := restarted.analyticsByDay([]billingDayRange{scope}, "")
	if err != nil || len(choices) != 1 || len(pcs) != 1 {
		t.Fatalf("cache did not rebuild: %v %v %v", choices, pcs, err)
	}
	readTotals(140)
	summary, _, categories := cache.report(start, end, "PC Pro", "pc-1")
	if summary.CollectedAmount != 140 || len(categories) != 1 || categories[0].CollectedAmount != 140 {
		t.Fatalf("cached filtered summary mismatch: %+v %+v", summary, categories)
	}
	detail, _, _, err := restarted.analyticsByDay([]billingDayRange{scope}, "alex")
	if err != nil {
		t.Fatal(err)
	}
	byCustomer, _, _ := detail.report(start, end, "PC Pro", "PC1")
	if byCustomer != summary {
		t.Fatalf("raw and cached summaries differ: %+v %+v", byCustomer, summary)
	}
	csvPath := billingPCDayPath(billingStore.path, "PC1", scope.first)
	synced.AmountPaid = 75
	if err := writeDay(csvPath, scope.first, []Session{synced}); err != nil {
		t.Fatal(err)
	}
	fresh, err := restarted.cachedDailyAnalytics(scope)
	if err != nil {
		t.Fatal(err)
	}
	revised, _, _ := fresh.report(start, end, "", "")
	if revised.CollectedAmount != 75 {
		t.Fatalf("external edit was missed: %+v", revised)
	}
	if err := os.Remove(csvPath); err != nil {
		t.Fatal(err)
	}
	fresh, err = restarted.cachedDailyAnalytics(scope)
	if err != nil || len(fresh) != 0 || len(restarted.dailyTotals.Files) != 0 {
		t.Fatalf("deleted CSV stayed in cache: %+v %v", fresh, err)
	}
}
