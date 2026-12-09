//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
)

type businessXLSXText struct {
	Text string `xml:"t"`
	Runs []struct {
		Text string `xml:"t"`
	} `xml:"r"`
}

func (t businessXLSXText) value() string {
	var result strings.Builder
	result.WriteString(t.Text)
	for _, run := range t.Runs {
		result.WriteString(run.Text)
	}
	return result.String()
}

type businessXLSXRow struct {
	Number int `xml:"r,attr"`
	Cells  []struct {
		Ref    string           `xml:"r,attr"`
		Type   string           `xml:"t,attr"`
		Value  string           `xml:"v"`
		Inline businessXLSXText `xml:"is"`
	} `xml:"c"`
}

type businessImport struct {
	Entries    []businessEntry `json:"entries"`
	Warnings   []string        `json:"warnings"`
	Duplicates int             `json:"duplicates"`
}

func importBusinessWorkbook(data []byte, today string) (businessImport, error) {
	var result businessImport
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return result, fmt.Errorf("select a valid .xlsx workbook")
	}
	decode := func(name string, target any) error {
		f, err := z.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		return xml.NewDecoder(io.LimitReader(f, 12<<20)).Decode(target)
	}
	var book struct {
		Settings struct {
			Date1904 string `xml:"date1904,attr"`
		} `xml:"workbookPr"`
		Sheets []struct {
			Name string `xml:"name,attr"`
			ID   string `xml:"id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := decode("xl/workbook.xml", &book); err != nil {
		return result, err
	}
	var relationships struct {
		Items []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := decode("xl/_rels/workbook.xml.rels", &relationships); err != nil {
		return result, err
	}
	paths := map[string]string{}
	for _, r := range relationships.Items {
		if strings.HasPrefix(r.Target, "/") {
			paths[r.ID] = strings.TrimPrefix(r.Target, "/")
		} else {
			paths[r.ID] = path.Join("xl", r.Target)
		}
	}
	var shared struct {
		Items []businessXLSXText `xml:"si"`
	}
	for _, f := range z.File {
		if f.Name == "xl/sharedStrings.xml" {
			if err := decode(f.Name, &shared); err != nil {
				return result, err
			}
			break
		}
	}
	sheets := map[string][]businessXLSXRow{}
	for _, s := range book.Sheets {
		key := strings.ToLower(strings.TrimSpace(s.Name))
		// Only these tabs supply records. Income and modeled sales are never imported.
		if key != "expensesrecord" && key != "fnb analysis" && key != "assetsdetails" {
			continue
		}
		var table struct {
			Rows []businessXLSXRow `xml:"sheetData>row"`
		}
		if err := decode(paths[s.ID], &table); err != nil {
			return result, fmt.Errorf("read %s: %w", s.Name, err)
		}
		sheets[key] = table.Rows
	}
	if len(sheets["expensesrecord"]) == 0 {
		return result, fmt.Errorf("the workbook needs an ExpensesRecord sheet")
	}
	values := func(row businessXLSXRow) map[string]string {
		fields := map[string]string{}
		for _, c := range row.Cells {
			col := strings.TrimRight(c.Ref, "0123456789")
			value := c.Value
			switch c.Type {
			case "s":
				i, err := strconv.Atoi(value)
				if err == nil && i >= 0 && i < len(shared.Items) {
					value = shared.Items[i].value()
				}
			case "inlineStr":
				value = c.Inline.value()
			case "e":
				value = ""
			}
			fields[col] = strings.TrimSpace(value)
		}
		return fields
	}
	date1904 := book.Settings.Date1904 == "1" || book.Settings.Date1904 == "true"
	date := func(value string) string {
		if len(value) >= 10 {
			if t, err := time.Parse(time.DateOnly, value[:10]); err == nil {
				return t.Format(time.DateOnly)
			}
		}
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || n < 1 || n > 2950000 {
			return ""
		}
		epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
		if date1904 {
			epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
		} else if n < 60 {
			epoch = epoch.AddDate(0, 0, 1)
		}
		return epoch.AddDate(0, 0, int(n)).Format(time.DateOnly)
	}
	amount := func(value string) int64 {
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || math.Abs(n) > 1e10 {
			return 0
		}
		return int64(math.Round(n * 100))
	}
	keyFor := func(e businessEntry) string {
		return fmt.Sprintf("%s|%s|%d", strings.ToLower(strings.Join(strings.Fields(e.Detail), " ")), strings.ToLower(e.PaidBy), e.Amount)
	}
	matches := map[string][]int{}
	for _, tab := range []string{"expensesrecord", "fnb analysis"} {
		headers := values(sheets["expensesrecord"][0])
		for _, row := range sheets[tab] {
			if row.Number < 2 {
				continue
			}
			c := values(row)
			for _, col := range []string{"B", "C", "D"} {
				cost := amount(c[col])
				if c["A"] == "" || cost == 0 {
					continue
				}
				e := businessEntry{Kind: "expense", Detail: c["A"], Date: date(c["F"]), Amount: cost, Class: "review", PaidBy: headers[col], Source: fmt.Sprintf("%s!%s%d", tab, col, row.Number)}
				if col == "D" {
					e.PaidBy = c["E"]
					e.Shared = true
				}
				key := keyFor(e)
				if tab == "fnb analysis" {
					e.Class = "operating"
					e.Category = "Food & beverage"
					// Match one source row at a time. Preserve the date from ExpensesRecord when present.
					for j, i := range matches[key] {
						other := result.Entries[i]
						if other.Date != "" && e.Date != "" && other.Date != e.Date {
							continue
						}
						result.Entries[i].Class = e.Class
						result.Entries[i].Category = e.Category
						if other.Date == "" {
							result.Entries[i].Date = e.Date
						}
						matches[key] = append(matches[key][:j], matches[key][j+1:]...)
						result.Duplicates++
						cost = 0
						break
					}
					if cost == 0 {
						continue
					}
				} else {
					matches[key] = append(matches[key], len(result.Entries))
				}
				result.Entries = append(result.Entries, e)
			}
			if tab == "expensesrecord" && amount(c["K"]) > 0 && c["I"] != "" && c["J"] != "" {
				result.Entries = append(result.Entries, businessEntry{Kind: "transfer", Detail: "Partner transfer", Date: date(c["H"]), PaidBy: c["I"], To: c["J"], Amount: amount(c["K"]), Source: fmt.Sprintf("ExpensesRecord!K%d", row.Number)})
			}
		}
	}
	for _, row := range sheets["assetsdetails"] {
		if row.Number < 2 {
			continue
		}
		c := values(row)
		if c["B"] != "" {
			result.Entries = append(result.Entries, businessEntry{Kind: "asset", Detail: c["B"], AssetID: c["A"], Location: c["C"], PaidBy: c["D"], Amount: amount(c["E"]), Source: fmt.Sprintf("AssetsDetails!B%d", row.Number)})
		}
	}
	assignedToday, unclassified := 0, 0
	for i := range result.Entries {
		e := &result.Entries[i]
		if e.Kind == "expense" && e.Date == "" {
			e.Date = today
			assignedToday++
		}
		if e.Class == "review" {
			unclassified++
		}
	}
	result.Warnings = append(result.Warnings, "IncomeReord and projected F&B sales and profit were skipped.")
	if assignedToday > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%d expenses had no date and were assigned %s (Asia/Kolkata).", assignedToday, today))
	}
	if unclassified > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%d expenses need classification before they affect profit or payback.", unclassified))
	}
	return result, nil
}
