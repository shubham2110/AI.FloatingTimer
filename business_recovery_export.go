//go:build windows

package main

import (
	"fmt"
	"slices"
	"strings"
)

type businessDailyCollections struct{ game, snacks int }

type businessRecoveryMonth struct {
	game, snacks, operating, invested int64
}

func buildBusinessRecoverySheet(entries []businessEntry, income map[string]businessDailyCollections, through string) string {
	periods := map[string]businessRecoveryMonth{}
	for day, collections := range income {
		if day > through {
			continue
		}
		month := day[:7]
		p := periods[month]
		p.game += int64(collections.game) * 100
		p.snacks += int64(collections.snacks) * 100
		periods[month] = p
	}
	var reviewExpenses int64
	for _, entry := range entries {
		if entry.Kind != "expense" || entry.Date > through {
			continue
		}
		month := "Undated"
		if len(entry.Date) >= 7 {
			month = entry.Date[:7]
		}
		p := periods[month]
		switch entry.Class {
		case "operating":
			p.operating += entry.Amount
		case "investment":
			p.invested += entry.Amount
		default:
			reviewExpenses += entry.Amount
			continue
		}
		periods[month] = p
	}
	months := make([]string, 0, len(periods))
	for month := range periods {
		if month != "Undated" {
			months = append(months, month)
		}
	}
	slices.Sort(months)
	slices.Reverse(months)
	if _, ok := periods["Undated"]; ok {
		months = append(months, "Undated")
	}
	if len(months) == 0 {
		months = append(months, through[:7])
	}
	var total businessRecoveryMonth
	for _, p := range periods {
		total.game += p.game
		total.snacks += p.snacks
		total.operating += p.operating
		total.invested += p.invested
	}
	var xml strings.Builder
	xml.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><cols><col min="1" max="1" width="36" customWidth="1"/><col min="2" max="12" width="22" customWidth="1"/></cols><sheetData>`)
	row := func(i int, cells map[string]businessExportCell) {
		columns := make([]string, 0, len(cells))
		for col := range cells {
			columns = append(columns, col)
		}
		writeBusinessRow(&xml, fmt.Sprintf(` r="%d"`, i), i, "", cells, columns, nil)
	}
	rupees := func(paise int64) float64 { return float64(paise) / 100 }
	number := func(paise int64) businessExportCell { return businessNumber(rupees(paise)) }
	formula := func(expression string, paise int64) businessExportCell {
		return businessFormula(expression, rupees(paise))
	}
	row(1, map[string]businessExportCell{"A": businessText("Money recovery and profit")})
	row(2, map[string]businessExportCell{"A": businessText("Through " + through + " | INR | Asia/Kolkata")})
	row(3, map[string]businessExportCell{"A": businessText("Profit = app collections less recorded operating expenses. Setup spending is shown separately.")})
	row(4, map[string]businessExportCell{"A": businessText("Recovery is capped at setup investment. Transfers and asset valuations are excluded.")})
	row(5, map[string]businessExportCell{"A": businessText("Expenses awaiting classification"), "B": number(reviewExpenses)})
	first, last := 10, 9+len(months)
	collected := total.game + total.snacks
	profit := collected - total.operating
	recovered := min(max(0, total.invested), max(0, profit))
	row(7, map[string]businessExportCell{"A": businessText("Lifetime totals"),
		"B": formula(fmt.Sprintf("SUM(B%d:B%d)", first, last), total.game),
		"C": formula(fmt.Sprintf("SUM(C%d:C%d)", first, last), total.snacks), "D": formula(fmt.Sprintf("SUM(D%d:D%d)", first, last), collected),
		"E": formula(fmt.Sprintf("SUM(E%d:E%d)", first, last), total.operating),
		"F": formula("D7-E7", profit), "G": formula(fmt.Sprintf("SUM(G%d:G%d)", first, last), total.invested),
		"I": formula("MIN(MAX(G7,0),MAX(F7,0))", recovered), "J": formula("MAX(0,G7-I7)", max(0, total.invested-recovered)),
		"K": formula("F7-G7", profit-total.invested),
	})
	labels := map[string]string{"A": "Period", "B": "Game collections", "C": "Snack collections", "D": "Total collected",
		"E": "Operating expenses", "F": "Operating cash profit", "G": "Setup investment", "H": "Cumulative invested",
		"I": "Recovered", "J": "Remaining investment", "K": "Cash after setup"}
	headers := map[string]businessExportCell{}
	for col, label := range labels {
		headers[col] = businessText(label)
	}
	row(9, headers)
	runningInvestment, runningProfit := total.invested, profit
	for i, month := range months {
		n := i + first
		p := periods[month]
		runningRecovered := min(max(0, runningInvestment), max(0, runningProfit))
		row(n, map[string]businessExportCell{
			"A": businessText(month), "B": number(p.game), "C": number(p.snacks), "D": formula(fmt.Sprintf("B%d+C%d", n, n), p.game+p.snacks),
			"E": number(p.operating), "F": formula(fmt.Sprintf("D%d-E%d", n, n), p.game+p.snacks-p.operating), "G": number(p.invested),
			"H": formula(fmt.Sprintf("SUM(G%d:G$%d)", n, last), runningInvestment),
			"I": formula(fmt.Sprintf("MIN(MAX(H%d,0),MAX(SUM(F%d:F$%d),0))", n, n, last), runningRecovered),
			"J": formula(fmt.Sprintf("MAX(0,H%d-I%d)", n, n), max(0, runningInvestment-runningRecovered)),
			"K": formula(fmt.Sprintf("SUM(F%d:F$%d)-H%d", n, last, n), runningProfit-runningInvestment),
		})
		runningInvestment -= p.invested
		runningProfit -= p.game + p.snacks - p.operating
	}
	xml.WriteString("</sheetData></worksheet>")
	return xml.String()
}
