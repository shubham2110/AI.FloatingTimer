//go:build windows

package main

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestBusinessUsesBillingCollectionsAndOperatingExpensesOnly(t *testing.T) {
	ledger := businessLedger{Entries: []businessEntry{
		{Kind: "expense", Class: "investment", Amount: 40000, Date: "2026-08-01"},
		{Kind: "expense", Class: "operating", Amount: 10000, Date: "2026-09-04"},
		{Kind: "expense", Class: "review", Amount: 100000, Date: "2026-09-04"},
		{Kind: "transfer", PaidBy: "A", To: "B", Amount: 9999, Date: "2026-09-04"},
		{Kind: "asset", Amount: 12345, Date: "2026-09-04"},
	}}
	cache := billingAnalyticsByDay{
		"2026-09-04": {{Totals: BillingAnalyticsCategory{CollectedAmount: 200, BilledAmount: 300}}},
	}
	got := calculateBusiness(ledger, cache, "2026-09-30")
	if got.Collected != 20000 || got.Operating != 10000 || got.Surplus != 10000 ||
		got.Investment != 40000 {
		t.Fatalf("unexpected Business totals: %+v", got)
	}
}

func TestBusinessResetRequiresCurrentRevisionAndReenablesImport(t *testing.T) {
	s := &businessStore{file: filepath.Join(t.TempDir(), "business-ledger.json")}
	ledger := businessLedger{Imported: true, Entries: []businessEntry{{ID: "a", Kind: "expense", Detail: "Sample", Amount: 123}}}
	if err := s.save(ledger); err != nil {
		t.Fatal(err)
	}
	reset := func(revision string) int {
		body, _ := json.Marshal(map[string]string{"revision": revision})
		req := httptest.NewRequest(http.MethodDelete, "/api/business", strings.NewReader(string(body)))
		w := httptest.NewRecorder()
		s.reset(w, req)
		return w.Code
	}
	if status := reset("old-revision"); status != 409 {
		t.Fatalf("stale reset returned %d", status)
	}
	if got, err := s.load(); err != nil || len(got.Entries) != 1 {
		t.Fatalf("stale reset changed the ledger: %+v %v", got, err)
	}
	if status := reset(reconcileDigest(ledger)); status != 200 {
		t.Fatalf("reset returned %d", status)
	}
	if got, err := s.load(); err != nil || got.Imported || len(got.Entries) != 0 {
		t.Fatalf("reset did not reenable import: %+v %v", got, err)
	}
}

func TestBusinessRecordsPaginationAndBulkClassification(t *testing.T) {
	s := &businessStore{file: filepath.Join(t.TempDir(), "business-ledger.json")}
	ledger := businessLedger{Entries: []businessEntry{
		{ID: "shared-a", Kind: "expense", Detail: "Desk", Date: "2026-12-02", Shared: true, Class: "review"},
		{ID: "shared-b", Kind: "expense", Detail: "Chair", Date: "2026-12-01", Shared: true, Class: "review"},
		{ID: "private", Kind: "expense", Detail: "Personal item", Date: "2026-12-03", Class: "review"},
		{ID: "asset", Kind: "asset", Detail: "Monitor", Date: "2026-12-04"},
	}}
	if err := s.save(ledger); err != nil {
		t.Fatal(err)
	}
	page := httptest.NewRecorder()
	s.records(page, httptest.NewRequest(http.MethodGet, "/api/business/records?kind=expense&scope=shared&limit=1&page=2", nil))
	var result struct {
		Rows               []businessEntry
		Total, Page, Pages int
		Revision           string
	}
	if err := json.Unmarshal(page.Body.Bytes(), &result); err != nil || result.Total != 2 || result.Pages != 2 || result.Page != 2 || len(result.Rows) != 1 || result.Rows[0].ID != "shared-b" {
		t.Fatalf("unexpected page: %d %s", page.Code, page.Body)
	}
	bulk := httptest.NewRecorder()
	data, _ := json.Marshal(map[string]any{"revision": result.Revision, "all": true, "filter": businessRecordFilter{Kind: "expense", Scope: "shared", Review: true}, "class": "investment", "category": "Equipment"})
	s.classify(bulk, httptest.NewRequest(http.MethodPost, "/api/business/classify", strings.NewReader(string(data))))
	if bulk.Code != 200 || !strings.Contains(bulk.Body.String(), `"updated":2`) {
		t.Fatalf("bulk edit failed: %d %s", bulk.Code, bulk.Body)
	}
	got, err := s.load()
	if err != nil || got.Entries[0].Class != "investment" || got.Entries[1].Class != "investment" || got.Entries[1].Category != "Equipment" || got.Entries[2].Class != "review" || got.Entries[3].Class != "" {
		t.Fatalf("changed a record outside the selected filter: %+v %v", got, err)
	}
}

func TestBusinessPartnerFundingSeparatesDirectExpensesAndTransfers(t *testing.T) {
	ledger := businessLedger{Entries: []businessEntry{
		{Kind: "expense", PaidBy: "Shubham", Shared: true, Amount: 8963400},
		{Kind: "expense", PaidBy: "Sourabh", Shared: true, Amount: 23840500},
		{Kind: "expense", PaidBy: "Shubham", Amount: 5865000},
		{Kind: "expense", PaidBy: "Sourabh", Amount: 3600000},
		{Kind: "transfer", PaidBy: "shubham", To: "Sourabh", Amount: 7485000},
		{Kind: "asset", PaidBy: "Sourabh", Amount: 1000000},
	}}
	got := calculateBusiness(ledger, nil, "2026-09-30")
	if got.SharedFunding != 32803900 || got.TotalFunding != 42268900 || len(got.Partners) != 2 ||
		got.Partners["Shubham"] != (businessPartnerFunding{Shared: 8963400, Private: 5865000, Sent: 7485000, SharedTransfers: 7485000}) ||
		got.Partners["Sourabh"] != (businessPartnerFunding{Shared: 23840500, Private: 3600000, Received: 7485000, SharedTransfers: -7485000}) {
		t.Fatalf("partner transfers or expenses were counted incorrectly: %+v", got)
	}
}

func TestLifetimeMoneyAndShopTransfers(t *testing.T) {
	ledger := businessLedger{Entries: []businessEntry{
		{Kind: "expense", PaidBy: "A", Shared: true, Amount: 4000, Class: "investment", Date: "2026-08-01"},
		{Kind: "expense", PaidBy: "B", Shared: true, Amount: 4000, Class: "investment", Date: "2026-09-01"},
		{Kind: "expense", PaidBy: "Shop Account", Shared: true, Amount: 2000, Class: "operating", Date: "2026-08-05"},
		{Kind: "expense", PaidBy: "B", Amount: 1000, Class: "operating", Date: "2026-09-02"},
		{Kind: "transfer", PaidBy: "A", To: "Shop Account", Amount: 2000, Date: "2026-08-03"},
		{Kind: "transfer", PaidBy: "Shop Account", To: "A", Amount: 500, Date: "2026-09-01"},
	}}
	cache := billingAnalyticsByDay{"2026-08-08": {{Totals: BillingAnalyticsCategory{CollectedAmount: 90}}},
		"2026-09-03": {{Totals: BillingAnalyticsCategory{CollectedAmount: 20}}},
		"2026-10-01": {{Totals: BillingAnalyticsCategory{CollectedAmount: 50}}}}
	got := calculateBusiness(ledger, cache, "2026-09-30")
	if got.Collected != 11000 || got.Operating != 3000 || got.Surplus != 8000 || got.Investment != 8000 ||
		got.SharedFunding != 8000 || got.TotalFunding != 10500 || got.Partners["A"].SharedTransfers != 1500 || len(got.Partners) != 2 {
		t.Fatalf("lifetime totals or Shop Account transfers are wrong: %+v", got)
	}
	zero := calculateBusiness(ledger, nil, "2026-09-30")
	if zero.Collected != 0 || zero.Investment != 8000 || zero.Surplus != -3000 {
		t.Fatalf("expenses should show a loss without changing invested: %+v", zero)
	}
}

func TestBusinessClassificationFilter(t *testing.T) {
	f := businessRecordFilter{Kind: "expense", Scope: "shared", Class: "operating"}
	if !f.matches(businessEntry{Kind: "expense", Shared: true, Class: "operating"}) ||
		f.matches(businessEntry{Kind: "expense", Shared: true, Class: "investment"}) ||
		f.matches(businessEntry{Kind: "expense", Class: "operating"}) {
		t.Fatal("classification filter did not compose with expense type")
	}
}

func TestBusinessExportPreservesAbsoluteExcelFilterReferences(t *testing.T) {
	xmlText := `<worksheet><sheetData><row r="1"><c r="A1"><v>1</v></c></row><row r="2"><c r="A2" s="2"/></row></sheetData><autoFilter ref="$A$1:$K$19"/></worksheet>`
	data, err := patchBusinessSheet(xmlText, businessExportRows{2: {"A": businessText("Chairs & desks")}}, []string{"A"}, "$A$1:$K$124")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data, `ref="$A$1:$K$124"`) || !strings.Contains(data, "Chairs &amp; desks") {
		t.Fatalf("did not write both records and exact filter range: %s", data)
	}
	d := xml.NewDecoder(strings.NewReader(data))
	for {
		_, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestShopWithdrawalCanBeBalancedByHalfTransferOrEqualWithdrawal(t *testing.T) {
	base := []businessEntry{
		{Kind: "expense", PaidBy: "A", Shared: true, Amount: 10000, Date: "2026-12-10"},
		{Kind: "expense", PaidBy: "B", Shared: true, Amount: 10000, Date: "2026-12-10"},
		{Kind: "transfer", PaidBy: "Shop Account", To: "A", Amount: 1000, Date: "2026-12-10"},
	}
	diff := func(rows []businessEntry) int64 {
		p := calculateBusiness(businessLedger{Entries: rows}, nil, "2026-12-10").Partners
		return p["B"].Shared + p["B"].SharedTransfers - p["A"].Shared - p["A"].SharedTransfers
	}
	if diff(base) != 1000 {
		t.Fatal("withdrawing INR 10 did not reduce the partner's shared funding by INR 10")
	}
	for _, settlement := range []businessEntry{
		{Kind: "transfer", PaidBy: "A", To: "B", Amount: 500, Date: "2026-12-10"},
		{Kind: "transfer", PaidBy: "Shop Account", To: "B", Amount: 1000, Date: "2026-12-10"},
		{Kind: "transfer", PaidBy: "A", To: "Shop Account", Amount: 1000, Date: "2026-12-10"},
	} {
		if diff(append(base, settlement)) != 0 {
			t.Fatalf("unbalanced settlement %+v", settlement)
		}
	}
}

func TestBusinessRecoverySheetUsesCollectionsAndCapsRecovery(t *testing.T) {
	entries := []businessEntry{
		{Kind: "expense", Class: "investment", Amount: 50000, Date: "2026-10-01"},
		{Kind: "expense", Class: "operating", Amount: 12000, Date: "2026-11-01"},
		{Kind: "expense", Class: "review", Amount: 500, Date: "2026-11-02"},
		{Kind: "transfer", Amount: 25000, Date: "2026-11-02"},
	}
	sheet := buildBusinessRecoverySheet(entries, map[string]businessDailyCollections{
		"2026-11-05": {game: 140, snacks: 60},
		"2026-12-05": {game: 200},
	}, "2026-11-30")
	for _, want := range []string{
		`<c r="D7"><f>SUM(D10:D11)</f><v>200</v></c>`,
		`<c r="F7"><f>D7-E7</f><v>80</v></c>`,
		`<c r="G7"><f>SUM(G10:G11)</f><v>500</v></c>`,
		`<c r="J7"><f>MAX(0,G7-I7)</f><v>420</v></c>`,
	} {
		if !strings.Contains(sheet, want) {
			t.Errorf("missing recovery cell %q", want)
		}
	}
	loss := buildBusinessRecoverySheet(entries, nil, "2026-11-30")
	if !strings.Contains(loss, `<c r="J7"><f>MAX(0,G7-I7)</f><v>500</v></c>`) {
		t.Fatal("operating loss pushed the remaining investment above the invested amount")
	}
}
