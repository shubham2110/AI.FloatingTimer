//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestFullBillingArchiveDailyDetailsAndSummaries(t *testing.T) {
	days := map[string][]billingArchiveRow{
		"2026-11-30": {
			{Session{ID: "first", PCName: "PC1", CustomerName: "Alex & Sam", Category: "PC Pro", FinalAmount: 100, AmountPaid: 90, Status: "closed", payments: []paymentRecord{{ID: "payment-first", Amount: 90}}}, `PC1\2026-11-30.csv`},
			{Session{ID: "removed-row", PCName: "PC2", CustomerName: "Removed customer", FinalAmount: 500, AmountPaid: 500, Status: "removed"}, `PC2\2026-11-30.csv`},
		},
		"2026-12-01": {
			{Session{ID: "second", PCName: "PC2", CustomerName: "Casey", Category: "PS5", FinalAmount: 50, AmountPaid: 50, Status: "closed"}, `PC2\2026-12-01.csv`},
		},
		"2026-12-02": nil,
	}
	var buffer bytes.Buffer
	if err := writeBillingArchive(&buffer, days); err != nil {
		t.Fatal(err)
	}
	book, err := zip.NewReader(bytes.NewReader(buffer.Bytes()), int64(buffer.Len()))
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string][]string{
		"xl/workbook.xml":          {`name="Overview" sheetId="1"`, `name="By PC" sheetId="2"`, `name="By Category" sheetId="3"`, `name="2026-11-30"`, `name="2026-12-01"`, `name="2026-12-02"`},
		"xl/worksheets/sheet1.xml": {"SUM(H7:H9)</f><v>140</v>"},
		"xl/worksheets/sheet2.xml": {"PC1", "PC2"},
		"xl/worksheets/sheet3.xml": {"PC Pro", "PS5"},
		"xl/worksheets/sheet4.xml": {"Alex &amp; Sam", "Removed customer", "payment-first", `PC2\2026-11-30.csv`, `<c r="AH7"`, `autoFilter ref="E6:AH8"`},
		"xl/worksheets/sheet5.xml": {"Casey"},
	}
	for path, expected := range checks {
		part, err := book.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range expected {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
	}
}
