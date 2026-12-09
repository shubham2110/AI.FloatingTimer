//go:build windows

package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type billingArchiveRow struct {
	session Session
	source  string
}

func (s *BillingStore) billingArchive() (map[string][]billingArchiveRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.require(); err != nil {
		return nil, err
	}
	days := map[string][]billingArchiveRow{}
	err := s.walkBillingDays(func(path, day string, _ os.DirEntry) error {
		ledger := dailyLedger{}
		if err := ledger.readDay(path, day); err != nil {
			return err
		}
		source, err := filepath.Rel(s.path, path)
		if err != nil {
			return err
		}
		if _, ok := days[day]; !ok {
			days[day] = nil
		}
		for _, row := range ledger.sessions {
			days[day] = append(days[day], billingArchiveRow{row, source})
		}
		return nil
	})
	return days, err
}

func buildBillingArchive() ([]byte, string, error) {
	rows, err := billingStore.billingArchive()
	if err != nil {
		return nil, "", err
	}
	var workbook bytes.Buffer
	if err := writeBillingArchive(&workbook, rows); err != nil {
		return nil, "", err
	}
	return workbook.Bytes(), "billing-full-history.xlsx", nil
}

var archiveMetrics = []string{"Transactions", "Gaming sessions", "Game bill", "Snack bill", "Total billed", "Collected", "Outstanding"}

func archiveValues(total BillingAnalyticsCategory) []int {
	return []int{total.SessionCount + total.StandaloneSnackSales, total.SessionCount, total.GameAmount, total.SnackAmount, total.BilledAmount, total.CollectedAmount, total.Outstanding}
}

func archiveMetricStyle(i int) int {
	if i < 2 {
		return 5
	}
	return 3
}

func writeBillingArchive(output io.Writer, days map[string][]billingArchiveRow) error {
	overview := &billingExcelSheet{name: "Overview"}
	overview.row(2, billingExcelCell{text: "Full billing history", style: 1})
	overview.row(3, excelText("All stored billing days and PCs | Asia/Kolkata | INR"))
	overview.row(4, excelText("Removed transactions appear in detail and are excluded from totals. Collections follow the session date."))
	overview.row(6, excelHeaders(append([]string{"Billing day"}, archiveMetrics...)...)...)
	byPC := map[string]BillingAnalyticsCategory{}
	byCategory := map[string]BillingAnalyticsCategory{}
	var total BillingAnalyticsCategory
	sheets := []*billingExcelSheet{overview}
	sortedDays := slices.Sorted(maps.Keys(days))
	for i, day := range sortedDays {
		rows := days[day]
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i].session, rows[j].session
			if a.StartedAt != b.StartedAt {
				return a.StartedAt < b.StartedAt
			}
			return a.ID < b.ID
		})
		var daily BillingAnalyticsCategory
		for _, row := range rows {
			x := row.session
			if x.Status == "removed" {
				continue
			}
			daily.addSession(x)
			pc := strings.TrimSpace(x.PCName)
			if pc == "" {
				pc = "Unassigned"
			}
			category := strings.TrimSpace(x.Category)
			if category == "" {
				category = "Uncategorized"
			}
			pcTotal, categoryTotal := byPC[pc], byCategory[category]
			pcTotal.addSession(x)
			categoryTotal.addSession(x)
			byPC[pc], byCategory[category] = pcTotal, categoryTotal
		}
		total.addTotals(daily)
		sheet, err := archiveDaySheet(day, rows, daily)
		if err != nil {
			return err
		}
		sheets = append(sheets, sheet)
		cells := []billingExcelCell{excelText(day)}
		for j, value := range archiveValues(daily) {
			cells = append(cells, excelFormula(fmt.Sprintf("'%s'!C%d", day, 7+j), value, archiveMetricStyle(j)))
		}
		overview.row(i+7, cells...)
	}
	if len(sortedDays) == 0 {
		overview.row(7, excelText("No billing CSVs found."))
	} else {
		cells := []billingExcelCell{{text: "All days", style: 2}}
		for i, value := range archiveValues(total) {
			col := excelColumn(i + 3)
			cells = append(cells, excelFormula(fmt.Sprintf("SUM(%s7:%s%d)", col, col, len(sortedDays)+6), value, archiveMetricStyle(i)))
		}
		overview.row(len(sortedDays)+7, cells...)
	}
	sheets = slices.Insert(sheets, 1, archiveBreakdown("By PC", "PC", byPC), archiveBreakdown("By Category", "Category", byCategory))
	return packageBillingExcel(output, sheets)
}

func archiveBreakdown(name, label string, groups map[string]BillingAnalyticsCategory) *billingExcelSheet {
	sheet := &billingExcelSheet{name: name}
	sheet.row(2, billingExcelCell{text: "Billing totals " + strings.ToLower(name), style: 1})
	sheet.row(3, excelText("Full history | INR"))
	sheet.row(6, excelHeaders(append([]string{label}, archiveMetrics...)...)...)
	for i, key := range slices.Sorted(maps.Keys(groups)) {
		cells := []billingExcelCell{excelText(key)}
		for j, value := range archiveValues(groups[key]) {
			cells = append(cells, billingExcelCell{value: value, style: archiveMetricStyle(j)})
		}
		sheet.row(i+7, cells...)
	}
	return sheet
}

func archiveDaySheet(day string, rows []billingArchiveRow, total BillingAnalyticsCategory) (*billingExcelSheet, error) {
	sheet := &billingExcelSheet{name: day, columns: `<col min="1" max="1" width="2" customWidth="1"/><col min="2" max="2" width="22" customWidth="1"/><col min="3" max="3" width="16" customWidth="1"/><col min="4" max="4" width="3" customWidth="1"/><col min="5" max="5" width="34" customWidth="1"/><col min="6" max="8" width="22" customWidth="1"/><col min="9" max="16" width="17" customWidth="1"/><col min="17" max="39" width="26" customWidth="1"/>`}
	sheet.row(2, billingExcelCell{text: "Transactions | " + day, style: 1})
	sheet.row(3, excelText("All PCs | Asia/Kolkata | INR"))
	// Keep the customer and transaction amounts at the left of the detail.
	order := []int{8, 5, 2, 4, 7, 6, 23, 15, 28, 16, 17, 18, 0, 1, 3, 9, 10, 11, 12, 13, 14, 19, 20, 21, 22, 24, 25, 26, 27}
	headings := []string{"Daily summary", "Value", ""}
	for _, index := range order {
		headings = append(headings, dailyHeader[index])
	}
	headings = append(headings, "Source CSV")
	sheet.row(6, excelHeaders(headings...)...)
	if len(rows) > 0 {
		sheet.autoFilter = fmt.Sprintf("E6:%s%d", excelColumn(5+len(order)), 6+len(rows))
	}
	values := archiveValues(total)
	for i := 0; i < max(len(rows), len(values)); i++ {
		cells := make([]billingExcelCell, 3, 4+len(order))
		if i < len(values) {
			cells[0] = excelText(archiveMetrics[i])
			cells[1] = billingExcelCell{value: values[i], style: archiveMetricStyle(i)}
		}
		if i < len(rows) {
			detail, err := billingCSVRow(rows[i].session)
			if err != nil {
				return nil, err
			}
			for _, index := range order {
				cell := excelText(detail[index])
				switch index {
				case 6, 11, 12, 23:
					if value, err := strconv.Atoi(detail[index]); err == nil {
						cell = billingExcelCell{value: value, style: 5}
					}
				case 14, 15, 16, 24, 28:
					if value, err := strconv.Atoi(detail[index]); err == nil {
						cell = excelAmount(value)
					}
				}
				cells = append(cells, cell)
			}
			cells = append(cells, excelText(rows[i].source))
		}
		sheet.row(i+7, cells...)
	}
	return sheet, nil
}
