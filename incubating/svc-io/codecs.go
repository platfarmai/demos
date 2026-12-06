package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// ColumnSpec describes a single column validation & export-masking rule in an IOProfile.
type ColumnSpec struct {
	Key      string `json:"key"`
	Header   string `json:"header"`
	Required bool   `json:"required"`
	Type     string `json:"type"`           // "string" | "int" | "float" | "email"
	Mask     string `json:"mask,omitempty"` // "" | "email" | "phone" | "secret"
}

// MaskValue applies column-level export desensitization ("email" | "phone" | "secret").
func MaskValue(s, maskType string) string {
	s = strings.TrimSpace(s)
	m := strings.ToLower(strings.TrimSpace(maskType))
	if s == "" || m == "" {
		return s
	}
	switch m {
	case "email":
		if at := strings.IndexByte(s, '@'); at > 0 {
			localRunes := []rune(s[:at])
			return string(localRunes[:1]) + "***" + s[at:]
		}
		return maskKeepEnds(s)
	case "phone", "secret":
		return maskKeepEnds(s)
	default:
		return s
	}
}

func maskKeepEnds(s string) string {
	runes := []rune(s)
	n := len(runes)
	if n >= 7 {
		return string(runes[:3]) + "****" + string(runes[n-4:])
	}
	if n > 2 {
		return string(runes[:1]) + "****" + string(runes[n-1:])
	}
	return "****"
}

// ApplyColumnMasks returns a transformed copy of rows with ColumnSpec.Mask applied before export encoding.
func ApplyColumnMasks(rows []map[string]any, cols []ColumnSpec) []map[string]any {
	hasMask := false
	for _, c := range cols {
		if strings.TrimSpace(c.Mask) != "" {
			hasMask = true
			break
		}
	}
	if !hasMask || len(rows) == 0 {
		return rows
	}

	masked := make([]map[string]any, len(rows))
	for i, r := range rows {
		cp := make(map[string]any, len(r))
		for k, v := range r {
			cp[k] = v
		}
		for _, c := range cols {
			if strings.TrimSpace(c.Mask) == "" {
				continue
			}
			if val, ok := cp[c.Key]; ok && val != nil {
				cp[c.Key] = MaskValue(stringifyValue(val), c.Mask)
			} else if c.Header != "" {
				if hval, hok := cp[c.Header]; hok && hval != nil {
					cp[c.Key] = MaskValue(stringifyValue(hval), c.Mask)
				}
			}
		}
		masked[i] = cp
	}
	return masked
}

func (c ColumnSpec) DisplayHeader() string {
	if strings.TrimSpace(c.Header) != "" {
		return strings.TrimSpace(c.Header)
	}
	return strings.TrimSpace(c.Key)
}

// ParsedRow represents a decoded row with its 1-based source line/row number.
type ParsedRow struct {
	RowNum int            `json:"rowNum"`
	Data   map[string]any `json:"data"`
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// InferColumns derives deterministic ColumnSpec definitions from dynamic rows when no profile columns exist.
func InferColumns(rows []map[string]any) []ColumnSpec {
	seen := make(map[string]bool)
	var keys []string
	for _, r := range rows {
		for k := range r {
			k = strings.TrimSpace(k)
			if k != "" && !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	cols := make([]ColumnSpec, 0, len(keys))
	for _, k := range keys {
		cols = append(cols, ColumnSpec{
			Key:    k,
			Header: k,
			Type:   "string",
		})
	}
	return cols
}

func resolveColumns(cols []ColumnSpec, rows []map[string]any) []ColumnSpec {
	if len(cols) > 0 {
		return cols
	}
	return InferColumns(rows)
}

// ValidateAndCoerceRow checks a decoded row against profile ColumnSpecs and returns coerced values or a human-readable error reason.
func ValidateAndCoerceRow(raw map[string]any, cols []ColumnSpec) (map[string]any, string) {
	clean := make(map[string]any, len(raw))
	for k, v := range raw {
		clean[k] = v
	}
	if len(cols) == 0 {
		return clean, ""
	}

	var errs []string
	for _, col := range cols {
		key := strings.TrimSpace(col.Key)
		if key == "" {
			continue
		}
		label := col.DisplayHeader()
		val, exists := raw[key]
		if !exists && col.Header != "" {
			if hv, hok := raw[col.Header]; hok {
				val = hv
				exists = true
				delete(clean, col.Header)
			}
		}

		strVal := stringifyValue(val)
		if !exists || strVal == "" {
			if col.Required {
				errs = append(errs, fmt.Sprintf("字段 %s(%s) 为必填项", label, key))
			} else {
				delete(clean, key)
			}
			continue
		}

		switch strings.ToLower(strings.TrimSpace(col.Type)) {
		case "int", "integer":
			iv, ok := parseFlexibleInt(strVal)
			if !ok {
				errs = append(errs, fmt.Sprintf("字段 %s(%s) 必须为整数（当前值: %q）", label, key, strVal))
				continue
			}
			clean[key] = iv

		case "float", "number", "decimal":
			fv, err := strconv.ParseFloat(strVal, 64)
			if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
				errs = append(errs, fmt.Sprintf("字段 %s(%s) 必须为有效数值（当前值: %q）", label, key, strVal))
				continue
			}
			clean[key] = fv

		case "email":
			at := strings.IndexByte(strVal, '@')
			if at <= 0 || at >= len(strVal)-1 || strings.ContainsAny(strVal, " \t\r\n") || !strings.Contains(strVal[at+1:], ".") {
				errs = append(errs, fmt.Sprintf("字段 %s(%s) 邮箱格式无效（当前值: %q）", label, key, strVal))
				continue
			}
			clean[key] = strVal

		default:
			clean[key] = strVal
		}
	}

	if len(errs) > 0 {
		return nil, strings.Join(errs, "; ")
	}
	return clean, ""
}

func parseFlexibleInt(s string) (int64, bool) {
	if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
		return iv, true
	}
	if fv, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
		if math.Trunc(fv) == fv && fv >= math.MinInt64 && fv <= math.MaxInt64 {
			return int64(fv), true
		}
	}
	return 0, false
}

func stringifyValue(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return strings.TrimSpace(t.String())
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case int32:
		return strconv.FormatInt(int64(t), 10)
	case float64:
		if math.Trunc(t) == t && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(t), 'f', -1, 32)
	case bool:
		return strconv.FormatBool(t)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return strings.TrimSpace(fmt.Sprint(t))
		}
		return strings.TrimSpace(string(b))
	}
}

func cellRawAndNumeric(v any, colType string) (string, bool) {
	if v == nil {
		return "", false
	}
	switch t := v.(type) {
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case int32:
		return strconv.FormatInt(int64(t), 10), true
	case uint:
		return strconv.FormatUint(uint64(t), 10), true
	case uint64:
		return strconv.FormatUint(t, 10), true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return "", false
		}
		if math.Trunc(t) == t && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10), true
		}
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case float32:
		f := float64(t)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		return strconv.FormatFloat(f, 'f', -1, 32), true
	case json.Number:
		s := strings.TrimSpace(t.String())
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return s, true
		}
		return s, false
	case string:
		s := t
		ct := strings.ToLower(strings.TrimSpace(colType))
		if (ct == "int" || ct == "integer" || ct == "float" || ct == "number") && strings.TrimSpace(s) != "" {
			if fv, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
				return strings.TrimSpace(s), true
			}
		}
		return s, false
	default:
		return stringifyValue(v), false
	}
}

// EscapeCSVFormula neutralizes spreadsheet formula injection (=, +, -, @ at cell start) on text cells.
func EscapeCSVFormula(s string, isNumeric bool) string {
	if isNumeric || s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@':
		return "'" + s
	default:
		return s
	}
}

// ── 1. UTF-8 BOM CSV Codec ──────────────────────────────────────────

// EncodeCSV writes UTF-8 BOM + header row + formula-escaped data rows (applying ColumnSpec masks if configured).
func EncodeCSV(cols []ColumnSpec, rows []map[string]any) ([]byte, error) {
	cols = resolveColumns(cols, rows)
	rows = ApplyColumnMasks(rows, cols)

	var buf bytes.Buffer
	buf.Write(utf8BOM)

	w := csv.NewWriter(&buf)
	if len(cols) > 0 {
		headers := make([]string, len(cols))
		for i, c := range cols {
			headers[i] = EscapeCSVFormula(c.DisplayHeader(), false)
		}
		if err := w.Write(headers); err != nil {
			return nil, err
		}
	}

	for _, row := range rows {
		rec := make([]string, len(cols))
		for i, c := range cols {
			val, ok := row[c.Key]
			if !ok && c.Header != "" {
				val = row[c.Header]
			}
			str, isNum := cellRawAndNumeric(val, c.Type)
			rec[i] = EscapeCSVFormula(str, isNum)
		}
		if err := w.Write(rec); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeCSV strips optional UTF-8 BOM, maps header labels/keys to column keys, and yields ParsedRows.
func DecodeCSV(raw []byte, cols []ColumnSpec) ([]ParsedRow, error) {
	trimmed := bytes.TrimPrefix(raw, utf8BOM)
	r := csv.NewReader(bytes.NewReader(trimmed))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	var grid [][]string
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("csv parse error: %w", err)
		}
		grid = append(grid, rec)
	}
	return MapSheetGrid(grid, cols), nil
}

// MapSheetGrid converts a 2D string table (row 0 = headers, row 1..N = data) into ParsedRows.
func MapSheetGrid(grid [][]string, cols []ColumnSpec) []ParsedRow {
	if len(grid) == 0 {
		return nil
	}

	headerLookup := make(map[string]string, len(cols)*2)
	for _, c := range cols {
		k := strings.TrimSpace(c.Key)
		h := strings.TrimSpace(c.Header)
		if k != "" {
			headerLookup[strings.ToLower(k)] = k
		}
		if h != "" && k != "" {
			headerLookup[strings.ToLower(h)] = k
		}
	}

	rawHeaders := grid[0]
	colKeys := make([]string, len(rawHeaders))
	for i, h := range rawHeaders {
		cleanH := strings.TrimSpace(strings.TrimPrefix(h, "\uFEFF"))
		if cleanH == "" {
			continue
		}
		if mapped, ok := headerLookup[strings.ToLower(cleanH)]; ok {
			colKeys[i] = mapped
		} else {
			colKeys[i] = cleanH
		}
	}

	var out []ParsedRow
	for rowIdx := 1; rowIdx < len(grid); rowIdx++ {
		cells := grid[rowIdx]
		allEmpty := true
		rowMap := make(map[string]any, len(colKeys))
		for colIdx, val := range cells {
			trimmedVal := strings.TrimSpace(val)
			if trimmedVal != "" {
				allEmpty = false
			}
			if colIdx < len(colKeys) && colKeys[colIdx] != "" {
				rowMap[colKeys[colIdx]] = trimmedVal
			}
		}
		if allEmpty {
			continue
		}
		out = append(out, ParsedRow{
			RowNum: rowIdx + 1, // 1-based spreadsheet row number (row 1 is header)
			Data:   rowMap,
		})
	}
	return out
}

// ── 2. Native Zero-CGO OpenXML .xlsx Codec ──────────────────────────

const (
	xlsxContentTypesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>
  <Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>
  <Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>
</Types>`

	xlsxRootRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>
</Relationships>`

	xlsxWorkbookRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>
</Relationships>`

	xlsxStylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>
  <fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>
  <borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders>
  <cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>
  <cellXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/></cellXfs>
</styleSheet>`
)

// EncodeXLSX writes a standards-compliant OpenXML .xlsx ZIP archive using zero external dependencies.
func EncodeXLSX(sheetName string, cols []ColumnSpec, rows []map[string]any) ([]byte, error) {
	cols = resolveColumns(cols, rows)
	rows = ApplyColumnMasks(rows, cols)
	safeSheet := sanitizeSheetName(sheetName)

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)

	writeZipEntry := func(name string, data []byte) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}

	if err := writeZipEntry("[Content_Types].xml", []byte(xlsxContentTypesXML)); err != nil {
		return nil, err
	}
	if err := writeZipEntry("_rels/.rels", []byte(xlsxRootRelsXML)); err != nil {
		return nil, err
	}

	wbXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="%s" sheetId="1" r:id="rId1"/>
  </sheets>
</workbook>`, xmlEscape(safeSheet))
	if err := writeZipEntry("xl/workbook.xml", []byte(wbXML)); err != nil {
		return nil, err
	}
	if err := writeZipEntry("xl/_rels/workbook.xml.rels", []byte(xlsxWorkbookRelsXML)); err != nil {
		return nil, err
	}
	if err := writeZipEntry("xl/styles.xml", []byte(xlsxStylesXML)); err != nil {
		return nil, err
	}

	var sheet bytes.Buffer
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	sheet.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)

	// Row 1: Header cells
	if len(cols) > 0 {
		sheet.WriteString(`<row r="1">`)
		for colIdx, c := range cols {
			ref := excelColName(colIdx) + "1"
			writeInlineStrCell(&sheet, ref, c.DisplayHeader())
		}
		sheet.WriteString(`</row>`)
	}

	// Row 2..N+1: Data cells
	for rIdx, row := range rows {
		excelRow := strconv.Itoa(rIdx + 2)
		sheet.WriteString(`<row r="` + excelRow + `">`)
		for colIdx, c := range cols {
			val, ok := row[c.Key]
			if !ok && c.Header != "" {
				val = row[c.Header]
			}
			str, isNum := cellRawAndNumeric(val, c.Type)
			if str == "" {
				continue
			}
			ref := excelColName(colIdx) + excelRow
			if isNum {
				sheet.WriteString(`<c r="` + ref + `" t="n"><v>` + xmlEscape(str) + `</v></c>`)
			} else {
				writeInlineStrCell(&sheet, ref, str)
			}
		}
		sheet.WriteString(`</row>`)
	}

	sheet.WriteString(`</sheetData></worksheet>`)
	if err := writeZipEntry("xl/worksheets/sheet1.xml", sheet.Bytes()); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, err
	}
	return zipBuf.Bytes(), nil
}

func writeInlineStrCell(buf *bytes.Buffer, ref, val string) {
	buf.WriteString(`<c r="` + ref + `" t="inlineStr"><is><t xml:space="preserve">`)
	buf.WriteString(xmlEscape(cleanXMLText(val)))
	buf.WriteString(`</t></is></c>`)
}

func sanitizeSheetName(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return "Sheet1"
	}
	replacer := strings.NewReplacer("\\", "_", "/", "_", "?", "_", "*", "_", "[", "(", "]", ")", ":", "_")
	s = replacer.Replace(s)
	runes := []rune(s)
	if len(runes) > 31 {
		s = string(runes[:31])
	}
	return cleanXMLText(s)
}

func cleanXMLText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' || r >= 0x20 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func excelColName(colIdx int) string {
	if colIdx < 0 {
		return "A"
	}
	var buf [8]byte
	pos := len(buf)
	n := colIdx
	for n >= 0 {
		pos--
		buf[pos] = byte('A' + (n % 26))
		n = n/26 - 1
	}
	return string(buf[pos:])
}

func parseExcelColRef(ref string) (int, bool) {
	col := 0
	found := false
	for i := 0; i < len(ref); i++ {
		ch := ref[i]
		if ch == '$' {
			continue
		}
		if ch >= 'A' && ch <= 'Z' {
			col = col*26 + int(ch-'A'+1)
			found = true
		} else if ch >= 'a' && ch <= 'z' {
			col = col*26 + int(ch-'a'+1)
			found = true
		} else {
			break
		}
	}
	if !found {
		return 0, false
	}
	return col - 1, true
}

type xlsxRichText struct {
	T string `xml:"t"`
	R []struct {
		T string `xml:"t"`
	} `xml:"r"`
}

func (rt xlsxRichText) String() string {
	if len(rt.R) == 0 {
		return rt.T
	}
	var b strings.Builder
	b.WriteString(rt.T)
	for _, run := range rt.R {
		b.WriteString(run.T)
	}
	return b.String()
}

type xlsxSST struct {
	SI []xlsxRichText `xml:"si"`
}

type xlsxWorksheet struct {
	SheetData struct {
		Rows []struct {
			R     int `xml:"r,attr"`
			Cells []struct {
				R  string       `xml:"r,attr"`
				T  string       `xml:"t,attr"`
				V  string       `xml:"v"`
				IS xlsxRichText `xml:"is"`
			} `xml:"c"`
		} `xml:"row"`
	} `xml:"sheetData"`
}

// DecodeXLSX reads an OpenXML .xlsx ZIP archive (supporting both sharedStrings.xml and inlineStr/numeric cells).
func DecodeXLSX(raw []byte) ([][]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("xlsx zip open failed: %w", err)
	}

	var sstFile, sheet1File, fallbackSheet *zip.File
	for _, f := range zr.File {
		norm := strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/")
		lower := strings.ToLower(norm)
		switch {
		case lower == "xl/sharedstrings.xml":
			sstFile = f
		case lower == "xl/worksheets/sheet1.xml":
			sheet1File = f
		case strings.HasPrefix(lower, "xl/worksheets/") && strings.HasSuffix(lower, ".xml") && fallbackSheet == nil:
			fallbackSheet = f
		}
	}
	if sheet1File == nil {
		sheet1File = fallbackSheet
	}
	if sheet1File == nil {
		return nil, errors.New("xlsx missing worksheet xml")
	}

	var sharedStrings []string
	if sstFile != nil {
		sstBytes, rErr := readZipFileLimited(sstFile, 32<<20)
		if rErr != nil {
			return nil, rErr
		}
		var sst xlsxSST
		if uErr := xml.Unmarshal(sstBytes, &sst); uErr != nil {
			return nil, fmt.Errorf("xlsx parse sharedStrings.xml: %w", uErr)
		}
		sharedStrings = make([]string, len(sst.SI))
		for i, item := range sst.SI {
			sharedStrings[i] = item.String()
		}
	}

	sheetBytes, err := readZipFileLimited(sheet1File, 64<<20)
	if err != nil {
		return nil, err
	}
	var ws xlsxWorksheet
	if err := xml.Unmarshal(sheetBytes, &ws); err != nil {
		return nil, fmt.Errorf("xlsx parse worksheet: %w", err)
	}

	grid := make([][]string, 0, len(ws.SheetData.Rows))
	for _, row := range ws.SheetData.Rows {
		var rowSlice []string
		nextCol := 0
		for _, cell := range row.Cells {
			colIdx := nextCol
			if parsedCol, ok := parseExcelColRef(cell.R); ok {
				colIdx = parsedCol
			}
			nextCol = colIdx + 1

			var val string
			switch cell.T {
			case "s":
				idx, convErr := strconv.Atoi(strings.TrimSpace(cell.V))
				if convErr == nil && idx >= 0 && idx < len(sharedStrings) {
					val = sharedStrings[idx]
				}
			case "inlineStr":
				val = cell.IS.String()
			case "b":
				switch strings.TrimSpace(cell.V) {
				case "1":
					val = "true"
				case "0":
					val = "false"
				default:
					val = cell.V
				}
			default:
				if cell.V != "" {
					val = cell.V
				} else {
					val = cell.IS.String()
				}
			}

			if colIdx >= len(rowSlice) {
				grown := make([]string, colIdx+1)
				copy(grown, rowSlice)
				rowSlice = grown
			}
			rowSlice[colIdx] = val
		}
		grid = append(grid, rowSlice)
	}
	return grid, nil
}

func readZipFileLimited(f *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}

// ── 3. NDJSON / JSONL Codec ─────────────────────────────────────────

// EncodeJSONL writes one compact JSON object per line.
func EncodeJSONL(cols []ColumnSpec, rows []map[string]any) ([]byte, error) {
	rows = ApplyColumnMasks(rows, cols)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, row := range rows {
		if len(cols) > 0 {
			ordered := make(map[string]any, len(cols))
			for _, c := range cols {
				if v, ok := row[c.Key]; ok {
					ordered[c.Key] = v
				} else if c.Header != "" {
					if hv, hok := row[c.Header]; hok {
						ordered[c.Key] = hv
					}
				}
			}
			for k, v := range row {
				if _, exists := ordered[k]; !exists {
					ordered[k] = v
				}
			}
			if err := enc.Encode(ordered); err != nil {
				return nil, err
			}
		} else {
			if err := enc.Encode(row); err != nil {
				return nil, err
			}
		}
	}
	return buf.Bytes(), nil
}

// DecodeJSONL parses newline-delimited JSON objects into ParsedRows.
func DecodeJSONL(raw []byte, cols []ColumnSpec) ([]ParsedRow, error) {
	trimmed := bytes.TrimPrefix(raw, utf8BOM)
	headerLookup := make(map[string]string, len(cols)*2)
	for _, c := range cols {
		if c.Key != "" {
			headerLookup[strings.ToLower(strings.TrimSpace(c.Key))] = strings.TrimSpace(c.Key)
		}
		if c.Header != "" && c.Key != "" {
			headerLookup[strings.ToLower(strings.TrimSpace(c.Header))] = strings.TrimSpace(c.Key)
		}
	}

	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 64*1024), 16<<20)

	var out []ParsedRow
	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil {
			return nil, fmt.Errorf("jsonl line %d parse error: %w", lineNum, err)
		}
		normalized := make(map[string]any, len(obj))
		for k, v := range obj {
			if mapped, ok := headerLookup[strings.ToLower(strings.TrimSpace(k))]; ok {
				normalized[mapped] = v
			} else {
				normalized[k] = v
			}
		}
		out = append(out, ParsedRow{
			RowNum: lineNum,
			Data:   normalized,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DetectFormat inspects payload magic bytes and optional format hint.
func DetectFormat(raw []byte, hint string) string {
	if bytes.HasPrefix(raw, []byte("PK\x03\x04")) {
		return "xlsx"
	}
	h := strings.ToLower(strings.TrimSpace(hint))
	if h == "jsonl" || h == "ndjson" {
		return "jsonl"
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, utf8BOM))
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return "jsonl"
	}
	if h == "xlsx" || h == "csv" {
		return h
	}
	return "csv"
}

func mimeForFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case "jsonl":
		return "application/x-ndjson"
	case "zip":
		return "application/zip"
	case "bin", "octet-stream":
		return "application/octet-stream"
	default:
		return "text/csv; charset=utf-8"
	}
}

func extForFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "xlsx":
		return ".xlsx"
	case "jsonl":
		return ".jsonl"
	case "zip":
		return ".zip"
	default:
		return ".csv"
	}
}
