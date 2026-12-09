//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestBillingExcelMonthlySheetsAndFormulas(t *testing.T) {
	start, err := billingDateStart("2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	end := start.AddDate(0, 0, 2)
	session := Session{
		StartedAt:   start.Format("2006-01-02T15:04:05Z07:00"),
		PaymentAt:   start.AddDate(0, 0, 1).Format("2006-01-02T15:04:05Z07:00"),
		FinalAmount: 100,
		AmountPaid:  100,
	}
	var data bytes.Buffer
	if err := writeBillingExcel(&data, []Session{session}, start, end); err != nil {
		t.Fatal(err)
	}
	workbook, err := zip.NewReader(bytes.NewReader(data.Bytes()), int64(data.Len()))
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string][]string{
		"xl/workbook.xml":          {`name="Consolidated" sheetId="1"`, `name="2026-11" sheetId="2"`, `name="2026-12" sheetId="3"`},
		"xl/worksheets/sheet1.xml": {"M11</f><v>100</v>", "SUM(G7:G8)</f><v>100</v>"},
		"xl/worksheets/sheet2.xml": {`<c r="I7" s="4"/>`, "SUM(I7:I7)</f><v>0</v>", "SUM(J7:J7)</f><v>100</v>"},
		"xl/worksheets/sheet3.xml": {"G7-I7</f><v>0</v>", "SUM(J7:J7)</f><v>0</v>", `<c r="F7" s="3"><v>0</v>`},
	}
	for _, file := range workbook.File {
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		part, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		decoder := xml.NewDecoder(bytes.NewReader(part))
		for {
			_, err := decoder.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", file.Name, err)
			}
		}
		for _, expected := range checks[file.Name] {
			if !strings.Contains(string(part), expected) {
				t.Errorf("%s should contain %q", file.Name, expected)
			}
		}
		delete(checks, file.Name)
	}
	if len(checks) != 0 {
		t.Fatalf("missing workbook parts: %v", checks)
	}
}
