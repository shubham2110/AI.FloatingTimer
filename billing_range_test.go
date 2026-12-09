//go:build windows

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBillingReportsSkipCSVFilesOutsideSelectedDays(t *testing.T) {
	configureBillingTest(t)
	start, err := billingDateStart("2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := billingStore.commitStart(Session{
		ID: "selected", PCName: "PC1", Status: "closed", Category: "PC Pro",
		FinalAmount: 120, AmountPaid: 100, PaymentStatus: "partial",
	}, start); err != nil {
		t.Fatal(err)
	}
	badDay := start.AddDate(0, 0, -5).Format(time.DateOnly)
	if err := os.WriteFile(filepath.Join(billingStore.path, badDay+".csv"), []byte("invalid CSV outside requested range"), 0600); err != nil {
		t.Fatal(err)
	}
	day := start.Format(time.DateOnly)
	request := httptest.NewRequest(http.MethodGet, "/api/sessions?date="+day, nil)
	response := httptest.NewRecorder()
	sessionsHandler(response, request)
	var rows []Session
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].ID != "selected" {
		t.Fatalf("history should read only the requested day: %d %s", response.Code, response.Body)
	}
	report, err := billingStore.reportRange(day, start.AddDate(0, 0, 1).Format(time.DateOnly))
	if err != nil || report.CollectedAmount != 100 || report.Outstanding != 20 || len(report.Records) != 1 {
		t.Fatalf("range should ignore invalid CSV outside requested days: %+v %v", report, err)
	}
}

func TestBillingAnalyticsCountsLateCollectionOnSessionDate(t *testing.T) {
	start, err := billingDateStart("2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	nextDay := start.AddDate(0, 0, 1)
	bill := Session{
		ID: "late-payment", Category: "PC Pro", StartedAt: start.Format(time.RFC3339),
		PaymentAt: nextDay.Format(time.RFC3339), FinalAmount: 110, AmountPaid: 100,
		payments: []paymentRecord{{Timestamp: nextDay.Format(time.RFC3339), Amount: 100}},
	}
	rows := []Session{bill}
	summary, days := billingAnalyticsForRange(rows, start, nextDay.AddDate(0, 0, 1))
	if summary.CollectedAmount != 100 || days[0].CollectedAmount != 100 || days[1].CollectedAmount != 0 {
		t.Fatalf("collections should follow session date: %+v %+v", summary, days)
	}
	totals := billingAnalyticsByDay{start.Format(time.DateOnly): groupDailyAnalytics(rows)}
	_, _, categories := totals.report(start, nextDay, "", "")
	_, _, nextCategories := totals.report(nextDay, nextDay.AddDate(0, 0, 1), "", "")
	if len(categories) != 1 || categories[0].CollectedAmount != 100 || len(nextCategories) != 0 {
		t.Fatalf("category collections should follow session date: %+v", categories)
	}
}
