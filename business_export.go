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
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type businessExportCell struct {
	text    string
	number  *float64
	formula string
}

type businessExportRows map[int]map[string]businessExportCell

func businessText(text string) businessExportCell { return businessExportCell{text: text} }
func businessNumber(n float64) businessExportCell { return businessExportCell{number: &n} }
func businessFormula(formula string, n float64) businessExportCell {
	return businessExportCell{number: &n, formula: formula}
}

func (s *businessStore) exportWorkbook(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	ledger, err := s.load()
	s.mu.Unlock()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	template := ledger.Template
	if r.ContentLength != 0 {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			businessError(w, 400, errors.New("could not read the Excel template (maximum 8 MB)"))
			return
		}
		if len(data) > 0 {
			template = data
		}
	}
	if len(template) == 0 {
		businessError(w, 400, errors.New("select the original GameZone.xlsx as the export template"))
		return
	}
	var sessions []Session
	if appConfig.Billing.Enabled {
		sessions, err = billingStore.sessions("", "")
		if err != nil {
			businessError(w, 500, err)
			return
		}
	}
	var output bytes.Buffer
	if err := writeBusinessExport(&output, template, ledger.Entries, sessions); err != nil {
		businessError(w, 400, err)
		return
	}
	w.Header().Set("Content-Type", billingExcelType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "GameZone-"+time.Now().In(billingTimezone).Format(time.DateOnly)+".xlsx"))
	_, _ = w.Write(output.Bytes())
}

func businessTemplatePaths(z *zip.Reader) (map[string]string, bool, error) {
	decode := func(name string, target any) error {
		f, err := z.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		return xml.NewDecoder(io.LimitReader(f, 2<<20)).Decode(target)
	}
	var workbook struct {
		Settings struct {
			Date1904 string `xml:"date1904,attr"`
		} `xml:"workbookPr"`
		Sheets []struct {
			Name string `xml:"name,attr"`
			ID   string `xml:"id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := decode("xl/workbook.xml", &workbook); err != nil {
		return nil, false, err
	}
	var rel struct {
		Files []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := decode("xl/_rels/workbook.xml.rels", &rel); err != nil {
		return nil, false, err
	}
	paths := map[string]string{}
	for _, sh := range workbook.Sheets {
		for _, f := range rel.Files {
			if sh.ID != f.ID {
				continue
			}
			if strings.HasPrefix(f.Target, "/") {
				paths[strings.ToLower(strings.TrimSpace(sh.Name))] = strings.TrimPrefix(f.Target, "/")
			} else {
				paths[strings.ToLower(strings.TrimSpace(sh.Name))] = path.Join("xl", f.Target)
			}
			break
		}
	}
	return paths, workbook.Settings.Date1904 == "1" || workbook.Settings.Date1904 == "true", nil
}

func businessExportDate(day string, date1904 bool) businessExportCell {
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return businessExportCell{}
	}
	epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	if date1904 {
		epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
	} else if d.Before(time.Date(1900, 3, 1, 0, 0, 0, 0, time.UTC)) {
		epoch = epoch.AddDate(0, 0, 1)
	}
	return businessNumber(float64(d.Unix()-epoch.Unix()) / 86400)
}

func businessExpenseCells(e businessEntry, date1904 bool) map[string]businessExportCell {
	cells := map[string]businessExportCell{"A": businessText(e.Detail), "F": businessExportDate(e.Date, date1904)}
	value := businessNumber(float64(e.Amount) / 100)
	switch {
	case !e.Shared && strings.EqualFold(e.PaidBy, "Shubham"):
		cells["B"] = value
	case !e.Shared && strings.EqualFold(e.PaidBy, "Sourabh"):
		cells["C"] = value
	default:
		cells["D"] = value
		cells["E"] = businessText(e.PaidBy)
	}
	return cells
}

func writeBusinessExport(output io.Writer, template []byte, entries []businessEntry, sessions []Session) error {
	z, err := zip.NewReader(bytes.NewReader(template), int64(len(template)))
	if err != nil {
		return errors.New("select the original GameZone.xlsx template")
	}
	paths, date1904, err := businessTemplatePaths(z)
	if err != nil {
		return err
	}
	for _, name := range []string{"expensesrecord", "incomereord", "assetsdetails", "fnb analysis"} {
		if paths[name] == "" {
			return fmt.Errorf("the Excel template is missing %s", name)
		}
	}
	expenses, transfers, assets, food := businessExportRows{}, businessExportRows{}, businessExportRows{}, businessExportRows{}
	sorted := slices.Clone(entries)
	slices.Reverse(sorted)
	slices.SortStableFunc(sorted, func(a, b businessEntry) int { return strings.Compare(b.Date, a.Date) })
	for _, e := range sorted {
		amount := businessNumber(float64(e.Amount) / 100)
		switch e.Kind {
		case "expense":
			expenses[len(expenses)+2] = businessExpenseCells(e, date1904)
			if strings.EqualFold(e.Category, "Food & beverage") {
				fnb := e
				fnb.Shared = true
				food[len(food)+2] = businessExpenseCells(fnb, date1904)
			}
		case "transfer":
			transfers[len(transfers)+2] = map[string]businessExportCell{"H": businessExportDate(e.Date, date1904), "I": businessText(exportBusinessPayer(e.PaidBy)), "J": businessText(exportBusinessPayer(e.To)), "K": amount}
		case "asset":
			assets[len(assets)+2] = map[string]businessExportCell{"A": businessText(e.AssetID), "B": businessText(e.Detail), "C": businessText(e.Location), "D": businessText(e.PaidBy), "E": amount}
		}
	}
	lastExpense := max(124, len(expenses)+1, len(transfers)+1)
	for row, cells := range transfers {
		if expenses[row] == nil {
			expenses[row] = map[string]businessExportCell{}
		}
		for col, value := range cells {
			expenses[row][col] = value
		}
	}
	incomeDays := map[string]businessDailyCollections{}
	for _, s := range sessions {
		day, err := billingDay(s)
		if err != nil || s.Status == "removed" {
			continue
		}
		t := incomeDays[day]
		snacks := min(max(0, s.AmountPaid), max(0, s.Snacks))
		t.snacks += snacks
		t.game += s.AmountPaid - snacks
		incomeDays[day] = t
	}
	days := make([]string, 0, len(incomeDays))
	for day := range incomeDays {
		days = append(days, day)
	}
	slices.Sort(days)
	slices.Reverse(days)
	income := businessExportRows{}
	cumulative := 0
	for _, day := range days {
		total := incomeDays[day]
		cumulative += total.game + total.snacks
	}
	for i, day := range days {
		row, totals := i+2, incomeDays[day]
		total := totals.game + totals.snacks
		income[row] = map[string]businessExportCell{
			"A": businessExportDate(day, date1904), "B": businessNumber(float64(totals.game)), "C": businessNumber(float64(totals.snacks)),
			"E": businessFormula(fmt.Sprintf("SUM(B%d:D%d)", row, row), float64(total)),
			"F": businessFormula(fmt.Sprintf("SUM(E%d:E$%d)", row, len(days)+1), float64(cumulative)),
		}
		cumulative -= total
	}
	lastFood := max(18, len(food)+1)

	type rewrite struct {
		rows   businessExportRows
		clear  []string
		filter string
	}
	sheets := map[string]rewrite{
		paths["expensesrecord"]: {expenses, strings.Fields("A B C D E F H I J K"), fmt.Sprintf("$A$1:$K$%d", lastExpense)},
		paths["incomereord"]:    {income, strings.Fields("A B C D E F"), ""},
		paths["assetsdetails"]:  {assets, strings.Fields("A B C D E"), ""},
		paths["fnb analysis"]:   {food, strings.Fields("A B C D E F G H"), fmt.Sprintf("$A$1:$AA$%d", lastFood+1)},
	}
	recoveryPath := paths["money recovery and profit"]
	if recoveryPath == "" {
		recoveryPath = paths["sheet1"]
	}
	addRecovery := recoveryPath == ""
	if addRecovery {
		recoveryPath = "xl/worksheets/business-recovery.xml"
	}
	recoveryXML := buildBusinessRecoverySheet(entries, incomeDays, time.Now().In(billingTimezone).Format(time.DateOnly))
	recoveryRels := path.Join(path.Dir(recoveryPath), "_rels", path.Base(recoveryPath)+".rels")
	writer := zip.NewWriter(output)
	for _, file := range z.File {
		if file.Name == recoveryRels {
			continue
		}
		if file.Name == recoveryPath {
			if err := writeWorkbookPart(writer, recoveryPath, recoveryXML); err != nil {
				return err
			}
			continue
		}
		change, modified := sheets[file.Name]
		if !modified && file.Name != "xl/workbook.xml" &&
			!(addRecovery && (file.Name == "xl/_rels/workbook.xml.rels" || file.Name == "[Content_Types].xml")) {
			if err := writer.Copy(file); err != nil {
				return err
			}
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(reader, (16<<20)+1))
		reader.Close()
		if err != nil {
			return err
		}
		if len(data) > 16<<20 {
			return errors.New("an Excel template sheet is too large")
		}
		text := string(data)
		if modified {
			text, err = patchBusinessSheet(text, change.rows, change.clear, change.filter)
			if err != nil {
				return err
			}
			if file.Name == paths["expensesrecord"] {
				text = clearBusinessExpenseFormulaCaches(text)
				if lastExpense > 1006 {
					text = businessExpenseSummaryRange.ReplaceAllString(text, fmt.Sprintf("${1}%d", lastExpense))
				}
				text = addShopTransfersToExpenseSettlement(text, max(1006, lastExpense))
			}
		} else if file.Name == "xl/workbook.xml" {
			if addRecovery {
				text = addBusinessRecoveryTab(text)
			} else if recoveryPath == paths["sheet1"] {
				text = businessPlanningTab.ReplaceAllStringFunc(text, func(match string) string {
					return strings.Replace(match, `name="Sheet1"`, `name="Money recovery and profit"`, 1)
				})
			}
			calc := `<calcPr fullCalcOnLoad="1" forceFullCalc="1"/>`
			if businessCalcPattern.MatchString(text) {
				text = businessCalcPattern.ReplaceAllString(text, calc)
			} else {
				text = strings.Replace(text, "</workbook>", calc+"</workbook>", 1)
			}
		}
		if addRecovery && file.Name == "xl/_rels/workbook.xml.rels" {
			text = strings.Replace(text, "</Relationships>", `<Relationship Id="rIdBusinessRecovery" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/business-recovery.xml"/></Relationships>`, 1)
		}
		if addRecovery && file.Name == "[Content_Types].xml" {
			text = strings.Replace(text, "</Types>", `<Override PartName="/xl/worksheets/business-recovery.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`, 1)
		}
		if err := writeWorkbookPart(writer, file.Name, text); err != nil {
			return err
		}
	}
	if addRecovery {
		if err := writeWorkbookPart(writer, recoveryPath, recoveryXML); err != nil {
			return err
		}
	}
	return writer.Close()
}

func writeWorkbookPart(w *zip.Writer, name, data string) error {
	part, err := w.Create(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(part, data)
	return err
}

func addBusinessRecoveryTab(workbook string) string {
	maxID := 0
	for _, m := range businessSheetID.FindAllStringSubmatch(workbook, -1) {
		id, _ := strconv.Atoi(m[1])
		maxID = max(maxID, id)
	}
	tab := fmt.Sprintf(`<sheet name="Money recovery and profit" sheetId="%d" r:id="rIdBusinessRecovery"/>`, maxID+1)
	return strings.Replace(workbook, "</sheets>", tab+"</sheets>", 1)
}

var (
	businessPlanningTab         = regexp.MustCompile(`<sheet\b[^>]*\bname="Sheet1"[^>]*/>`)
	businessSheetID             = regexp.MustCompile(`\bsheetId="([0-9]+)"`)
	businessRowPattern          = regexp.MustCompile(`(?s)<row\b([^>]*?)(?:/>|>(.*?)</row>)`)
	businessCellPattern         = regexp.MustCompile(`(?s)<c\b([^>]*?)(?:/>|>(.*?)</c>)`)
	businessRowRef              = regexp.MustCompile(`\br="([0-9]+)"`)
	businessCellRef             = regexp.MustCompile(`\br="([A-Z]+)[0-9]+"`)
	businessCellStyle           = regexp.MustCompile(`\bs="([0-9]+)"`)
	businessFilter              = regexp.MustCompile(`(<autoFilter\b[^>]*\bref=")[^"]+"`)
	businessCalcPattern         = regexp.MustCompile(`<calcPr\b[^>]*/>`)
	businessValuePattern        = regexp.MustCompile(`(?s)<v>.*?</v>`)
	businessExpenseSummaryRange = regexp.MustCompile(`(?i)([BCDEIJK])1006`)
)

func patchBusinessSheet(sheet string, changes businessExportRows, clear []string, filter string) (string, error) {
	const open = "<sheetData>"
	start := strings.Index(sheet, open)
	end := strings.Index(sheet, "</sheetData>")
	if start < 0 || end < start {
		return "", errors.New("the worksheet template has no sheet data")
	}
	data := sheet[start+len(open) : end]
	var out strings.Builder
	styles := map[string]string{}
	last := 0
	for _, match := range businessRowPattern.FindAllStringSubmatch(data, -1) {
		ref := businessRowRef.FindStringSubmatch(match[1])
		if len(ref) != 2 {
			return "", errors.New("invalid worksheet row")
		}
		row, _ := strconv.Atoi(ref[1])
		for missing := last + 1; missing < row; missing++ {
			if len(changes[missing]) > 0 {
				writeBusinessRow(&out, fmt.Sprintf(` r="%d"`, missing), missing, "", changes[missing], clear, styles)
			}
		}
		if row == 2 {
			for _, cell := range businessCellPattern.FindAllStringSubmatch(match[2], -1) {
				col, style := businessCellRef.FindStringSubmatch(cell[1]), businessCellStyle.FindStringSubmatch(cell[1])
				if len(col) == 2 && len(style) == 2 {
					styles[col[1]] = style[1]
				}
			}
		}
		if row == 1 {
			out.WriteString(match[0])
		} else {
			writeBusinessRow(&out, match[1], row, match[2], changes[row], clear, styles)
		}
		last = row
	}
	extra := make([]int, 0)
	for row := range changes {
		if row > last {
			extra = append(extra, row)
		}
	}
	slices.Sort(extra)
	for _, row := range extra {
		writeBusinessRow(&out, fmt.Sprintf(` r="%d"`, row), row, "", changes[row], clear, styles)
	}
	result := sheet[:start+len(open)] + out.String() + sheet[end:]
	if filter != "" {
		result = businessFilter.ReplaceAllStringFunc(result, func(match string) string {
			return businessFilter.FindStringSubmatch(match)[1] + filter + `"`
		})
	}
	return result, nil
}

func writeBusinessRow(out *strings.Builder, attrs string, row int, old string, changes map[string]businessExportCell, clear []string, defaults map[string]string) {
	cells := map[string]string{}
	styles := map[string]string{}
	for _, match := range businessCellPattern.FindAllStringSubmatch(old, -1) {
		col := businessCellRef.FindStringSubmatch(match[1])
		if len(col) != 2 {
			continue
		}
		cells[col[1]] = match[0]
		if style := businessCellStyle.FindStringSubmatch(match[1]); len(style) == 2 {
			styles[col[1]] = style[1]
		}
	}
	for _, col := range clear {
		value, replace := changes[col]
		_, exists := cells[col]
		if !exists && !replace {
			continue
		}
		style := styles[col]
		if style == "" {
			style = defaults[col]
		}
		var cell strings.Builder
		fmt.Fprintf(&cell, `<c r="%s%d"`, col, row)
		if style != "" {
			fmt.Fprintf(&cell, ` s="%s"`, style)
		}
		switch {
		case value.number != nil:
			cell.WriteString(">")
			if value.formula != "" {
				cell.WriteString("<f>")
				_ = xml.EscapeText(&cell, []byte(value.formula))
				cell.WriteString("</f>")
			}
			fmt.Fprintf(&cell, "<v>%s</v></c>", strconv.FormatFloat(*value.number, 'f', -1, 64))
		case value.text != "":
			cell.WriteString(` t="inlineStr"><is><t xml:space="preserve">`)
			_ = xml.EscapeText(&cell, []byte(value.text))
			cell.WriteString("</t></is></c>")
		default:
			cell.WriteString("/>")
		}
		cells[col] = cell.String()
	}
	keys := make([]string, 0, len(cells))
	for col := range cells {
		keys = append(keys, col)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	out.WriteString("<row" + attrs + ">")
	for _, col := range keys {
		out.WriteString(cells[col])
	}
	out.WriteString("</row>")
}

func exportBusinessPayer(name string) string {
	if strings.TrimSpace(name) != "" && businessPartnerName(name) == "" {
		return "Shop Account"
	}
	return name
}

func addShopTransfersToExpenseSettlement(sheet string, last int) string {
	return businessCellPattern.ReplaceAllStringFunc(sheet, func(cell string) string {
		attrs := businessCellPattern.FindStringSubmatch(cell)
		if len(attrs) != 3 || !strings.Contains(attrs[1], `r="O6"`) || !strings.Contains(cell, "</f>") {
			return cell
		}
		sum := func(from, to string) string {
			return fmt.Sprintf(`SUMIFS(K2:K%d,I2:I%d,"%s",J2:J%d,"%s")`, last, last, from, last, to)
		}
		shubham := sum("Shubham", "Shop Account") + "-" + sum("Shop Account", "Shubham")
		sourabh := sum("Sourabh", "Shop Account") + "-" + sum("Shop Account", "Sourabh")
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte("-("+shubham+"-("+sourabh+"))/2"))
		return strings.Replace(cell, "</f>", escaped.String()+"</f>", 1)
	})
}

func clearBusinessExpenseFormulaCaches(sheet string) string {
	return businessCellPattern.ReplaceAllStringFunc(sheet, func(cell string) string {
		ref := businessCellRef.FindStringSubmatch(cell)
		if len(ref) == 2 && slices.Contains([]string{"M", "N", "O"}, ref[1]) && strings.Contains(cell, "<f") {
			return businessValuePattern.ReplaceAllString(cell, "")
		}
		return cell
	})
}
