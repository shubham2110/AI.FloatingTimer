//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const billingExcelType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"

func billingExcelHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	workbook, filename, err := buildBillingExcel(r.URL.Query())
	if err != nil {
		writeBillingError(w, err)
		return
	}
	w.Header().Set("Content-Type", billingExcelType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(workbook)
}

func buildBillingExcel(query url.Values) ([]byte, string, error) {
	start, startErr := billingDateStart(query.Get("start"))
	last, endErr := billingDateStart(query.Get("end"))
	end := last.AddDate(0, 0, 1)
	if startErr != nil || endErr != nil || last.Before(start) || end.Sub(start) > 3660*24*time.Hour {
		return nil, "", apiError(http.StatusBadRequest, errors.New("select a valid date range of up to 10 years"))
	}
	sessions, err := billingStore.sessionsInBillingDays(billingDaysBetween(start, end))
	if err != nil {
		return nil, "", err
	}
	category, pc := query.Get("category"), query.Get("pc")
	customer := strings.ToLower(strings.TrimSpace(query.Get("customer")))
	filtered := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if billingAnalyticsMatches(session, category, pc, customer) {
			filtered = append(filtered, session)
		}
	}
	var workbook bytes.Buffer
	if err := writeBillingExcel(&workbook, filtered, start, end); err != nil {
		return nil, "", err
	}
	return workbook.Bytes(), fmt.Sprintf("billing-%s-to-%s.xlsx", start.Format(time.DateOnly), last.Format(time.DateOnly)), nil
}

type billingExcelSheet struct {
	name       string
	data       strings.Builder
	columns    string
	autoFilter string
}

type billingExcelCell struct {
	text    string
	formula string
	value   int
	style   int
}

func excelText(text string) billingExcelCell { return billingExcelCell{text: text} }
func excelAmount(value int) billingExcelCell { return billingExcelCell{value: value, style: 3} }
func excelFormula(formula string, value, style int) billingExcelCell {
	return billingExcelCell{formula: formula, value: value, style: style}
}

func excelColumn(number int) string {
	var letters [3]byte
	index := len(letters)
	for number > 0 {
		number--
		index--
		letters[index] = byte('A' + number%26)
		number /= 26
	}
	return string(letters[index:])
}

func (s *billingExcelSheet) row(number int, cells ...billingExcelCell) {
	fmt.Fprintf(&s.data, `<row r="%d">`, number)
	for i, cell := range cells {
		if cell == (billingExcelCell{}) {
			continue
		}
		ref := excelColumn(i+2) + strconv.Itoa(number)
		fmt.Fprintf(&s.data, `<c r="%s" s="%d"`, ref, cell.style)
		switch {
		case cell.formula != "":
			s.data.WriteString("><f>")
			_ = xml.EscapeText(&s.data, []byte(cell.formula))
			fmt.Fprintf(&s.data, "</f><v>%d</v></c>", cell.value)
		case cell.text != "":
			s.data.WriteString(` t="inlineStr"><is><t xml:space="preserve">`)
			_ = xml.EscapeText(&s.data, []byte(cell.text))
			s.data.WriteString("</t></is></c>")
		case cell.style == 4:
			s.data.WriteString("/>")
		default:
			fmt.Fprintf(&s.data, "><v>%d</v></c>", cell.value)
		}
	}
	s.data.WriteString("</row>")
}

func excelHeaders(labels ...string) []billingExcelCell {
	cells := make([]billingExcelCell, len(labels))
	for i, label := range labels {
		cells[i] = billingExcelCell{text: label, style: 2}
	}
	return cells
}

func writeBillingExcel(output io.Writer, sessions []Session, start, end time.Time) error {
	metrics := []string{"Sessions", "Game bill", "Snacks bill", "Total billed", "Collected", "Outstanding", "Expenses", "Net collected"}
	title := fmt.Sprintf("%s to %s", start.Format(time.DateOnly), end.AddDate(0, 0, -1).Format(time.DateOnly))
	overview := &billingExcelSheet{name: "Consolidated"}
	overview.row(2, billingExcelCell{text: "Billing report", style: 1})
	overview.row(3, excelText(title+" | Asia/Kolkata | INR"))
	overview.row(4, excelText("Enter expenses on the monthly tabs. Collections use the session date."))
	overview.row(6, excelHeaders(append([]string{"Month"}, metrics...)...)...)
	sheets := []*billingExcelSheet{overview}
	var totals [8]int
	for month := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, billingTimezone); month.Before(end); month = month.AddDate(0, 1, 0) {
		from, to := month, month.AddDate(0, 1, 0)
		if from.Before(start) {
			from = start
		}
		if to.After(end) {
			to = end
		}
		summary, days := billingAnalyticsForRange(sessions, from, to)
		sheet := &billingExcelSheet{name: month.Format("2006-01")}
		sheets = append(sheets, sheet)
		sheet.row(2, billingExcelCell{text: month.Format("January 2006"), style: 1})
		sheet.row(3, excelText(fmt.Sprintf("%s to %s | INR", from.Format(time.DateOnly), to.AddDate(0, 0, -1).Format(time.DateOnly))))
		sheet.row(4, excelText("Enter expenses in the blue cells."))
		sheet.row(6, excelHeaders(append(append([]string{"Date"}, metrics...), "", "Monthly summary", "Amount")...)...)
		values := [8]int{summary.SessionCount, summary.GameAmount, summary.SnackAmount, summary.BilledAmount, summary.CollectedAmount, summary.Outstanding, 0, summary.CollectedAmount}
		monthCells := []billingExcelCell{excelText(sheet.name)}
		for i, value := range values {
			style := 3
			if i == 0 {
				style = 5
			}
			monthCells = append(monthCells, excelFormula(fmt.Sprintf("'%s'!M%d", sheet.name, i+7), value, style))
			totals[i] += value
		}
		overview.row(len(sheets)+5, monthCells...)
		dayEnd := len(days) + 6
		for i := 0; i < max(len(days), len(metrics)); i++ {
			row := i + 7
			cells := make([]billingExcelCell, 12)
			if i < len(days) {
				day := days[i]
				copy(cells, []billingExcelCell{excelText(day.Date), {value: day.SessionCount, style: 5}, excelAmount(day.GameAmount), excelAmount(day.SnackAmount), excelAmount(day.BilledAmount), excelAmount(day.CollectedAmount), excelAmount(day.Outstanding), {style: 4}, excelFormula(fmt.Sprintf("G%d-I%d", row, row), day.CollectedAmount, 3)})
			}
			if i < len(metrics) {
				cells[10] = excelText(metrics[i])
				column := 'C' + i
				style := 3
				if i == 0 {
					style = 5
				}
				cells[11] = excelFormula(fmt.Sprintf("SUM(%c7:%c%d)", column, column, dayEnd), values[i], style)
			}
			sheet.row(row, cells...)
		}
	}
	totalRow := []billingExcelCell{{text: "Selected period total", style: 2}}
	for i, total := range totals {
		style := 3
		if i == 0 {
			style = 5
		}
		column := 'C' + i
		totalRow = append(totalRow, excelFormula(fmt.Sprintf("SUM(%c7:%c%d)", column, column, len(sheets)+5), total, style))
	}
	overview.row(len(sheets)+6, totalRow...)
	return packageBillingExcel(output, sheets)
}

func packageBillingExcel(output io.Writer, sheets []*billingExcelSheet) error {
	const mainNS = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	const officeNS = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	const packageNS = "http://schemas.openxmlformats.org/package/2006/relationships"
	const header = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`
	z := zip.NewWriter(output)
	write := func(name, data string) error {
		file, err := z.Create(name)
		if err != nil {
			return err
		}
		_, err = io.WriteString(file, header+data)
		return err
	}
	types := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`
	book := `<workbook xmlns="` + mainNS + `" xmlns:r="` + officeNS + `"><sheets>`
	rels := `<Relationships xmlns="` + packageNS + `"><Relationship Id="styles" Type="` + officeNS + `/styles" Target="styles.xml"/>`
	for i, sheet := range sheets {
		index := i + 1
		part := fmt.Sprintf("worksheets/sheet%d.xml", index)
		types += fmt.Sprintf(`<Override PartName="/xl/%s" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, part)
		book += fmt.Sprintf(`<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, sheet.name, index, index)
		rels += fmt.Sprintf(`<Relationship Id="rId%d" Type="%s/worksheet" Target="%s"/>`, index, officeNS, part)
		columns := sheet.columns
		if columns == "" {
			columns = `<col min="1" max="1" width="2" customWidth="1"/><col min="2" max="2" width="24" customWidth="1"/><col min="3" max="10" width="16" customWidth="1"/><col min="12" max="13" width="21" customWidth="1"/>`
		}
		body := `<worksheet xmlns="` + mainNS + `"><cols>` + columns + `</cols><sheetData>` + sheet.data.String() + `</sheetData>`
		if sheet.autoFilter != "" {
			body += `<autoFilter ref="` + sheet.autoFilter + `"/>`
		}
		body += `</worksheet>`
		if err := write("xl/"+part, body); err != nil {
			return err
		}
	}
	for _, part := range [][2]string{
		{"[Content_Types].xml", types + `</Types>`},
		{"_rels/.rels", `<Relationships xmlns="` + packageNS + `"><Relationship Id="rId1" Type="` + officeNS + `/officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", book + `</sheets><calcPr fullCalcOnLoad="1"/></workbook>`},
		{"xl/_rels/workbook.xml.rels", rels + `</Relationships>`},
		{"xl/styles.xml", `<styleSheet xmlns="` + mainNS + `"><fonts count="3"><font><sz val="10"/><name val="Calibri"/></font><font><b/><sz val="14"/><name val="Calibri"/></font><font><b/><color rgb="FFFFFFFF"/><sz val="10"/><name val="Calibri"/></font></fonts><fills count="4"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill><fill><patternFill patternType="solid"><fgColor rgb="FF184853"/><bgColor indexed="64"/></patternFill></fill><fill><patternFill patternType="solid"><fgColor rgb="FFE1EFFF"/><bgColor indexed="64"/></patternFill></fill></fills><borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="6"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/><xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/><xf numFmtId="0" fontId="2" fillId="2" borderId="0" xfId="0" applyFont="1" applyFill="1"/><xf numFmtId="3" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/><xf numFmtId="3" fontId="0" fillId="3" borderId="0" xfId="0" applyNumberFormat="1" applyFill="1"/><xf numFmtId="1" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/></cellXfs><cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`},
	} {
		if err := write(part[0], part[1]); err != nil {
			return err
		}
	}
	return z.Close()
}
