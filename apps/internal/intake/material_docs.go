package intake

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"golang.org/x/net/html"
)

// Bounded, passive reading of document attachments for the cv_material tool.
// Parsing never executes content, never writes, and fails one document alone.

const (
	maxDocOutput   = 64 << 10 // matches the plain-text ceiling in material_tools.go
	maxDocScan     = 16 << 20 // cap on decompressed/decoded bytes we will walk
	maxDocLines    = 200      // default number of lines/paragraphs per read
	maxDocLinesMax = 2000     // hard ceiling for one read
	maxDocCells    = 500      // cells walked when reading a sheet without a cell anchor
)

// DocLoc locates a bounded region inside a document. All fields are optional;
// an empty DocLoc means "read the beginning within bounds".
type DocLoc struct {
	Page      int    `json:"page,omitempty"`      // 1-based page (PDF)
	Paragraph int    `json:"paragraph,omitempty"` // 1-based paragraph/line inside page or document
	Sheet     string `json:"sheet,omitempty"`     // sheet name or 1-based index (xlsx)
	Cell      string `json:"cell,omitempty"`      // e.g. "B3" (xlsx, csv)
	Line      int    `json:"line,omitempty"`      // 1-based line (text, log, markdown, html)
	Count     int    `json:"count,omitempty"`     // lines/paragraphs to read from the anchor
}

// docSnippet is what a document reader returns: the bounded body plus what
// was actually covered and the size of the whole, so the cv_material adapter
// can report real coverage and unread gaps.
type docSnippet struct {
	body    string
	covered string // e.g. "第 10–40 行"
	total   string // e.g. "200 行"
	partial bool   // true when part of the document was not read
}

// documentSegment is the cv_material locator for document attachments.
// Bump the version whenever the parsing changes so derived results recompute.
var documentSegment = segmentReader{Version: "docs-3", Read: readDocumentAdapter}

func init() { materialSegment["document"] = documentSegment }

// readDocumentAdapter adapts the cv_material document locate fields
// (page / section / sheet+cells / lines) to the internal DocLoc readers.
func readDocumentAdapter(a Attachment, loc materialLocate, _ *speechTranscriber) (locateResult, error) {
	d := DocLoc{Page: loc.Page, Sheet: loc.Sheet, Cell: loc.Cells}
	switch {
	case loc.Section != "":
		n, err := resolveSection(a, loc.Section)
		if err != nil {
			return locateResult{}, err
		}
		d.Paragraph, d.Line, d.Count = n, n, maxDocLines
	case loc.Lines != "":
		line, count, err := parseLinesSpec(loc.Lines)
		if err != nil {
			return locateResult{}, err
		}
		d.Line, d.Count = line, count
	}
	s, err := readDocument(a, d)
	if err != nil {
		return locateResult{}, err
	}
	r := locateResult{Covered: "已读" + s.covered + "，共 " + s.total, Text: s.body}
	if s.partial {
		r.Gaps = append(r.Gaps, "读取范围之外的其余内容未读（"+s.total+"），可继续用其他定位读取")
	}
	return r, nil
}

// resolveSection maps a section anchor to a 1-based paragraph/line number:
// a bare number is used as-is, otherwise the first paragraph containing the
// anchor text is located.
func resolveSection(a Attachment, anchor string) (int, error) {
	if n := atoi(strings.TrimSpace(anchor)); n > 0 {
		return n, nil
	}
	lines, err := docAnchors(a)
	if err != nil {
		return 0, err
	}
	want := strings.ToLower(strings.TrimSpace(anchor))
	for i, l := range lines {
		if strings.Contains(strings.ToLower(l), want) {
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("找不到段落锚点 %q，请改用页码或行定位", anchor)
}

// docAnchors extracts the paragraph/line sequence used for section lookup.
func docAnchors(a Attachment) ([]string, error) {
	data := a.Data
	if data == nil {
		return nil, errors.New("附件内容不可用")
	}
	switch {
	case bytes.HasPrefix(data, []byte("%PDF")):
		doc, _ := pdfPages(data)
		var out []string
		for _, p := range doc.pages {
			out = append(out, p.Lines...)
		}
		return out, nil
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		xmlData, err := zipEntry(data, "word/document.xml")
		if err != nil {
			return nil, err
		}
		return docxParagraphs(xmlData)
	default:
		if isCSV(a.Name, a.ContentType) {
			rows := strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n")
			for i := range rows {
				rows[i] = strings.TrimSuffix(rows[i], "\r")
			}
			return rows, nil
		}
		if isHTML(a.Name, a.ContentType) {
			s, err := readHTML(a.Name, data, 0, maxDocLinesMax)
			if err != nil {
				return nil, err
			}
			return strings.Split(s.body, "\n"), nil
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return nil, fmt.Errorf("%s 不是可解析的文档格式，未能读取任何内容", a.Name)
		}
		return strings.Split(string(data), "\n"), nil
	}
}

// parseLinesSpec parses the protocol lines field: "10" or "10-40".
func parseLinesSpec(s string) (line, count int, err error) {
	s = strings.TrimSpace(s)
	if m := lineRangeRe.FindStringSubmatch(s); m != nil {
		a, b := atoi(m[1]), atoi(m[2])
		if a < 1 || b < a {
			return 0, 0, errors.New("lines 定位无效，需形如 10 或 10-40")
		}
		return a, b - a + 1, nil
	}
	if n := atoi(s); n >= 1 {
		return n, 1, nil
	}
	return 0, 0, errors.New("lines 定位无效，需形如 10 或 10-40")
}

var lineRangeRe = regexp.MustCompile(`^(\d+)\s*-\s*(\d+)$`)

// parseCellRange parses "B3" or "A1:B20" into inclusive column/row bounds.
func parseCellRange(ref string) (c1, r1, c2, r2 int, ok bool) {
	ref = strings.ToUpper(strings.TrimSpace(ref))
	if m := cellRangeRe.FindStringSubmatch(ref); m != nil {
		return colIndex(m[1]), atoi(m[2]), colIndex(m[3]), atoi(m[4]), true
	}
	if validCellRef(ref) {
		m := cellRefRe.FindStringSubmatch(ref)
		return colIndex(m[1]), atoi(m[2]), colIndex(m[1]), atoi(m[2]), true
	}
	return 0, 0, 0, 0, false
}

var cellRangeRe = regexp.MustCompile(`^([A-Z]{1,3})([0-9]{1,7}):([A-Z]{1,3})([0-9]{1,7})$`)

// colLetters renders a 1-based column number as spreadsheet letters.
func colLetters(col int) string {
	letters := ""
	for c := col; c > 0; c = (c - 1) / 26 {
		letters = string(rune('A'+(c-1)%26)) + letters
	}
	return letters
}

func validCellRef(cell string) bool {
	m := cellRefRe.FindStringSubmatch(cell)
	return m != nil && m[2] != "0"
}

var cellRefRe = regexp.MustCompile(`^([A-Za-z]{1,3})([0-9]{1,7})$`)

// ReadDocument returns bounded text extracted from a document attachment,
// followed by a one-line coverage note (what was read, what was not).
func ReadDocument(a dialog.Attachment, loc DocLoc) (string, error) {
	s, err := readDocument(a, loc)
	if err != nil {
		return "", err
	}
	return s.body + coverage(s), nil
}

func readDocument(a dialog.Attachment, loc DocLoc) (docSnippet, error) {
	data := a.Data
	if data == nil {
		return docSnippet{}, errors.New("附件内容不可用")
	}
	// Detect the real format by signature, not by extension: a wrong
	// extension must not block reading a well-formed document.
	switch {
	case bytes.HasPrefix(data, []byte("%PDF")):
		return readPDF(a.Name, data, loc)
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		return readOffice(a.Name, data, loc)
	default:
		if isCSV(a.Name, a.ContentType) {
			return readCSV(a.Name, data, loc)
		}
		if isHTML(a.Name, a.ContentType) {
			return readHTML(a.Name, data, loc.Line, loc.Count)
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return docSnippet{}, fmt.Errorf("%s 不是可解析的文档格式，未能读取任何内容", a.Name)
		}
		return readLines(a.Name, string(data), loc.Line, loc.Count)
	}
}

func isCSV(name, ct string) bool {
	switch strings.ToLower(ct) {
	case "text/csv", "application/csv":
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".csv") || strings.HasSuffix(lower, ".tsv")
}

func isHTML(name, ct string) bool {
	switch strings.ToLower(ct) {
	case "text/html", "application/xhtml+xml":
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm")
}

// coverage renders the trailing note required for bounded reads.
func coverage(s docSnippet) string {
	if s.partial {
		return fmt.Sprintf("\n（已读%s，共 %s；其余未读）", s.covered, s.total)
	}
	return fmt.Sprintf("\n（已读%s，共 %s）", s.covered, s.total)
}

// anchorRange resolves an optional 1-based anchor and count against a total,
// returning start (1-based) and the clamped number of items to read.
func anchorRange(anchor, count, total int) (start, n int) {
	if anchor <= 0 {
		anchor = 1
	}
	if anchor > total {
		anchor = total
	}
	if count <= 0 {
		count = maxDocLines
	}
	n = count
	if anchor-1+n > total {
		n = total - anchor + 1
	}
	return anchor, n
}

// boundedLines joins lines under the output ceiling and marks the unread tail.
func boundedLines(lines []string) string {
	var b strings.Builder
	used := 0
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		if i > 0 {
			b.WriteByte('\n')
			used++
		}
		if used+len(l) > maxDocOutput {
			b.WriteString("（输出已达上限，此后内容未读）")
			break
		}
		b.WriteString(l)
		used += len(l)
	}
	return b.String()
}

// ---- line-based reading: text, logs, markdown, and rendered HTML ----

func readLines(name, text string, line, count int) (docSnippet, error) {
	lines := strings.Split(text, "\n")
	start, n := anchorRange(line, count, len(lines))
	out := boundedLines(lines[start-1 : start-1+n])
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("第 %d–%d 行", start, start+n-1),
		total:   fmt.Sprintf("%d 行", len(lines)),
		partial: start > 1 || start-1+n < len(lines) || strings.Contains(out, "此后内容未读"),
	}, nil
}

// readHTML strips tags (keeping script/style contents out) and reads the
// visible text by line, so "visible content" can be revisited later.
func readHTML(name string, data []byte, line, count int) (docSnippet, error) {
	if len(data) > maxDocScan {
		data = data[:maxDocScan]
	}
	var text strings.Builder
	var skipped bool
	tok := html.NewTokenizer(bytes.NewReader(data))
	for {
		switch tok.Next() {
		case html.ErrorToken:
			return readLines(name, text.String(), line, count) //nolint:all // same signature
		case html.TextToken:
			if !skipped {
				text.Write(bytes.TrimSpace(tok.Text()))
				text.WriteByte('\n')
			}
		case html.StartTagToken:
			if n, _ := tok.TagName(); string(n) == "script" || string(n) == "style" {
				skipped = true
			} else if !skipped {
				text.WriteByte('\n')
			}
		case html.EndTagToken:
			if n, _ := tok.TagName(); string(n) == "script" || string(n) == "style" {
				skipped = false
			}
		}
	}
}

// ---- Word (.docx): paragraphs from word/document.xml ----

func readDocx(name string, data []byte, para, count int) (docSnippet, error) {
	xmlData, err := zipEntry(data, "word/document.xml")
	if err != nil {
		return docSnippet{}, err
	}
	paras, err := docxParagraphs(xmlData)
	if err != nil {
		return docSnippet{}, fmt.Errorf("%s 的 Word 内容无法解析", name)
	}
	if len(paras) == 0 {
		return docSnippet{}, fmt.Errorf("%s 的 Word 内容没有可提取的段落", name)
	}
	start, n := anchorRange(para, count, len(paras))
	out := boundedLines(paras[start-1 : start-1+n])
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("第 %d–%d 段", start, start+n-1),
		total:   fmt.Sprintf("%d 段", len(paras)),
		partial: start > 1 || start-1+n < len(paras) || strings.Contains(out, "此后内容未读"),
	}, nil
}

func docxParagraphs(xmlData []byte) ([]string, error) {
	dec := xml.NewDecoder(io.LimitReader(bytes.NewReader(xmlData), maxDocScan))
	dec.Strict = false
	var paras []string
	var cur strings.Builder
	inP := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return paras, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "p":
				inP = true
				cur.Reset()
			case "t":
				var s string
				if dec.DecodeElement(&s, &t) == nil {
					cur.WriteString(s)
				}
			case "tab":
				if inP {
					cur.WriteString("\t")
				}
			}
		case xml.EndElement:
			if t.Name.Local == "p" && inP {
				paras = append(paras, cur.String())
				inP = false
				if len(paras) > maxDocLinesMax*4 {
					return paras, nil
				}
			}
		}
	}
	return paras, nil
}

// ---- xlsx: shared strings + worksheet cells ----

type xlsxSheet struct{ Name, Path string }

type xlsxDoc struct {
	zr     *zip.Reader
	shared []string
	sheets []xlsxSheet
}

func readXlsx(name string, data []byte, loc DocLoc) (docSnippet, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return docSnippet{}, fmt.Errorf("%s 文件受损，表格内容无法解析", name)
	}
	d := &xlsxDoc{zr: zr}
	for _, f := range zr.File {
		if f.Name == "xl/sharedStrings.xml" {
			if b, err := zipRead(f); err == nil {
				d.shared = parseSharedStrings(b)
			}
		}
		if f.Name == "xl/workbook.xml" {
			if b, err := zipRead(f); err == nil {
				d.sheets = parseWorkbook(b)
			}
		}
	}
	if d.sheets == nil {
		// Fall back to positional sheet names when workbook.xml is absent.
		for _, f := range zr.File {
			if strings.HasPrefix(f.Name, "xl/worksheets/sheet") {
				d.sheets = append(d.sheets, xlsxSheet{Name: strings.TrimPrefix(f.Name, "xl/worksheets/"), Path: f.Name})
			}
		}
	}
	if len(d.sheets) == 0 {
		return docSnippet{}, fmt.Errorf("%s 中没有工作表，表格内容无法解析", name)
	}
	sheet := d.sheet(loc.Sheet)
	if sheet == nil {
		return docSnippet{}, fmt.Errorf("找不到工作表 %q，%s 共有 %d 个工作表", loc.Sheet, name, len(d.sheets))
	}
	sheetXML, err := d.sheetXML(sheet)
	if err != nil {
		return docSnippet{}, fmt.Errorf("%s 的工作表 %q 内容无法解析", name, sheet.Name)
	}
	if loc.Cell != "" {
		c1, r1, c2, r2, ok := parseCellRange(loc.Cell)
		if !ok {
			return docSnippet{}, errors.New("单元格定位无效，需形如 B3 或 A1:B20")
		}
		if c1 != c2 || r1 != r2 {
			return xlsxRange(name, sheetXML, d, sheet, c1, r1, c2, r2)
		}
		if v, found := cellValue(sheetXML, d, loc.Cell); found {
			return docSnippet{body: fmt.Sprintf("%s!%s = %s", sheet.Name, strings.ToUpper(loc.Cell), v), covered: fmt.Sprintf("%s!%s", sheet.Name, strings.ToUpper(loc.Cell)), total: "单个单元格"}, nil
		}
		return docSnippet{}, fmt.Errorf("工作表 %q 中没有单元格 %s 的值", sheet.Name, strings.ToUpper(loc.Cell))
	}
	rows := sheetRows(sheetXML, d)
	if len(rows) == 0 {
		return docSnippet{}, fmt.Errorf("工作表 %q 没有可提取的行", sheet.Name)
	}
	start, n := anchorRange(loc.Line, loc.Count, len(rows))
	out := boundedLines(rows[start-1 : start-1+n])
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("%s 第 %d–%d 行", sheet.Name, start, start+n-1),
		total:   fmt.Sprintf("%s 共 %d 行", sheet.Name, len(rows)),
		partial: start > 1 || start-1+n < len(rows) || strings.Contains(out, "此后内容未读"),
	}, nil
}

// xlsxRange reads a rectangular cell range, one rendered line per row.
func xlsxRange(name string, sheetXML []byte, d *xlsxDoc, sheet *xlsxSheet, c1, r1, c2, r2 int) (docSnippet, error) {
	capped := false
	if r2-r1+1 > maxDocLinesMax {
		r2 = r1 + maxDocLinesMax - 1
		capped = true
	}
	sd, err := parseSheet(sheetXML)
	if err != nil {
		return docSnippet{}, fmt.Errorf("%s 的工作表 %q 内容无法解析", name, sheet.Name)
	}
	vals := map[string]string{}
	for _, row := range sd.Row {
		for _, c := range row.C {
			vals[strings.ToUpper(c.R)] = d.resolve(c.T, c.V)
		}
	}
	var lines []string
	for r := r1; r <= r2; r++ {
		var b strings.Builder
		for c := c1; c <= c2; c++ {
			ref := colLetters(c) + strconv.Itoa(r)
			if v := vals[ref]; v != "" {
				if b.Len() > 0 {
					b.WriteString("\t")
				}
				fmt.Fprintf(&b, "%s = %s", ref, v)
			}
		}
		if b.Len() > 0 {
			lines = append(lines, b.String())
		}
	}
	if len(lines) == 0 {
		return docSnippet{}, fmt.Errorf("工作表 %q 在 %s:%s 范围内没有单元格值", sheet.Name, colLetters(c1)+strconv.Itoa(r1), colLetters(c2)+strconv.Itoa(r2))
	}
	out := boundedLines(lines)
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("%s!%s:%s", sheet.Name, colLetters(c1)+strconv.Itoa(r1), colLetters(c2)+strconv.Itoa(r2)),
		total:   fmt.Sprintf("%d 行", r2-r1+1),
		partial: capped,
	}, nil
}

func (d *xlsxDoc) sheet(ref string) *xlsxSheet {
	for i := range d.sheets {
		s := &d.sheets[i]
		if ref == "" || s.Name == ref || strconv.Itoa(i+1) == ref {
			return s
		}
	}
	return nil
}

func (d *xlsxDoc) sheetXML(s *xlsxSheet) ([]byte, error) {
	for _, f := range d.zr.File {
		if f.Name == s.Path {
			return zipRead(f)
		}
	}
	// Sheet ids may not match file order; fall back to position in the
	// worksheets/ directory listing.
	n := 0
	fmt.Sscanf(s.Path, "xl/worksheets/sheet%d.xml", &n)
	idx := 0
	for _, f := range d.zr.File {
		if strings.HasPrefix(f.Name, "xl/worksheets/sheet") {
			idx++
			if idx == n {
				return zipRead(f)
			}
		}
	}
	return nil, io.ErrUnexpectedEOF
}

func zipRead(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxDocScan))
}

func zipEntry(data []byte, name string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("文件受损，压缩容器无法解析")
	}
	for _, f := range zr.File {
		if f.Name == name {
			return zipRead(f)
		}
	}
	return nil, fmt.Errorf("压缩容器缺少 %s", name)
}

type xlsxCell struct {
	R string `xml:"r,attr"`
	T string `xml:"t,attr"`
	V string `xml:"v"`
}

type xlsxRow struct {
	C []xlsxCell `xml:"c"`
}

type xlsxSheetData struct {
	Row []xlsxRow `xml:"sheetData>row"`
}

func parseSharedStrings(data []byte) []string {
	var v struct {
		Si []struct {
			T string `xml:"t"`
		} `xml:"si"`
	}
	if xml.Unmarshal(data, &v) != nil {
		return nil
	}
	out := make([]string, len(v.Si))
	for i, s := range v.Si {
		out[i] = s.T
	}
	return out
}

func parseWorkbook(data []byte) []xlsxSheet {
	var v struct {
		Sheets []struct {
			Name    string `xml:"name,attr"`
			SheetID int    `xml:"sheetId,attr"`
		} `xml:"sheets>sheet"`
	}
	if xml.Unmarshal(data, &v) != nil {
		return nil
	}
	out := make([]xlsxSheet, 0, len(v.Sheets))
	for _, s := range v.Sheets {
		out = append(out, xlsxSheet{Name: s.Name, Path: fmt.Sprintf("xl/worksheets/sheet%d.xml", s.SheetID)})
	}
	return out
}

func parseSheet(data []byte) (*xlsxSheetData, error) {
	var sd xlsxSheetData
	if err := xml.Unmarshal(data, &sd); err != nil {
		return nil, err
	}
	return &sd, nil
}

func cellValue(sheetXML []byte, d *xlsxDoc, ref string) (string, bool) {
	sd, err := parseSheet(sheetXML)
	if err != nil {
		return "", false
	}
	want := strings.ToUpper(ref)
	for _, r := range sd.Row {
		for _, c := range r.C {
			if strings.EqualFold(c.R, want) {
				return d.resolve(c.T, c.V), true
			}
		}
	}
	return "", false
}

func sheetRows(sheetXML []byte, d *xlsxDoc) []string {
	sd, err := parseSheet(sheetXML)
	if err != nil {
		return nil
	}
	var rows []string
	walked := 0
	for _, r := range sd.Row {
		var b strings.Builder
		for _, c := range r.C {
			v := d.resolve(c.T, c.V)
			if v != "" {
				if b.Len() > 0 {
					b.WriteByte('\t')
				}
				b.WriteString(v)
			}
			walked++
			if walked > maxDocCells {
				return rows
			}
		}
		rows = append(rows, b.String())
	}
	return rows
}

func (d *xlsxDoc) resolve(t, v string) string {
	if t == "s" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(d.shared) {
			return d.shared[n]
		}
		return ""
	}
	return v
}

// ---- csv/tsv ----

func readCSV(name string, data []byte, loc DocLoc) (docSnippet, error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	rows := strings.Split(text, "\n")
	if loc.Cell != "" {
		c1, r1, c2, r2, ok := parseCellRange(loc.Cell)
		if !ok {
			return docSnippet{}, errors.New("单元格定位无效，需形如 B3 或 A1:B20")
		}
		if c1 != c2 || r1 != r2 {
			return csvRange(name, rows, sheetLabel(loc.Sheet, name), c1, r1, c2, r2)
		}
		if r1 < 1 || r1 > len(rows) {
			return docSnippet{}, fmt.Errorf("%s 没有第 %d 行，共 %d 行", name, r1, len(rows))
		}
		cols := splitCSVRow(rows[r1-1])
		if c1 < 1 || c1 > len(cols) {
			return docSnippet{}, fmt.Errorf("%s 第 %d 行没有第 %d 列，共 %d 列", name, r1, c1, len(cols))
		}
		ref := colLetters(c1) + strconv.Itoa(r1)
		return docSnippet{body: fmt.Sprintf("%s!%s = %s", sheetLabel(loc.Sheet, name), ref, cols[c1-1]), covered: fmt.Sprintf("%s!%s", sheetLabel(loc.Sheet, name), ref), total: "单个单元格"}, nil
	}
	start, n := anchorRange(loc.Line, loc.Count, len(rows))
	out := boundedLines(rows[start-1 : start-1+n])
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("第 %d–%d 行", start, start+n-1),
		total:   fmt.Sprintf("%d 行", len(rows)),
		partial: start > 1 || start-1+n < len(rows) || strings.Contains(out, "此后内容未读"),
	}, nil
}

// csvRange reads a rectangular cell range from raw CSV rows.
func csvRange(name string, rows []string, sheet string, c1, r1, c2, r2 int) (docSnippet, error) {
	capped := false
	if r2 > len(rows) {
		r2 = len(rows)
	}
	if r2-r1+1 > maxDocLinesMax {
		r2 = r1 + maxDocLinesMax - 1
		capped = true
	}
	var lines []string
	for r := r1; r <= r2; r++ {
		if r < 1 || r > len(rows) {
			continue
		}
		cols := splitCSVRow(rows[r-1])
		var b strings.Builder
		for c := c1; c <= c2; c++ {
			if c < 1 || c > len(cols) || cols[c-1] == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\t")
			}
			fmt.Fprintf(&b, "%s%d = %s", colLetters(c), r, cols[c-1])
		}
		if b.Len() > 0 {
			lines = append(lines, b.String())
		}
	}
	if len(lines) == 0 {
		return docSnippet{}, fmt.Errorf("%s 在 %s%d:%s%d 范围内没有单元格值", name, colLetters(c1), r1, colLetters(c2), r2)
	}
	out := boundedLines(lines)
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("%s!%s%d:%s%d", sheet, colLetters(c1), r1, colLetters(c2), r2),
		total:   fmt.Sprintf("%d 行", r2-r1+1),
		partial: capped,
	}, nil
}

func sheetLabel(sheet, name string) string {
	if sheet != "" {
		return sheet
	}
	return strings.TrimSuffix(name, ".csv")
}

func colIndex(letters string) int {
	n := 0
	for _, r := range strings.ToUpper(letters) {
		n = n*26 + int(r-'A') + 1
	}
	return n
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func splitCSVRow(line string) []string {
	line = strings.TrimSuffix(line, "\r")
	var cols []string
	var cur strings.Builder
	inQ := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inQ && c == '"':
			if i+1 < len(line) && line[i+1] == '"' {
				cur.WriteByte('"')
				i++
			} else {
				inQ = false
			}
		case c == '"' && cur.Len() == 0:
			inQ = true
		case c == ',' && !inQ:
			cols = append(cols, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(cols, cur.String())
}

// ---- PDF: bounded extraction of literal text from content streams, ----
// addressed through the real page tree so page numbers stay physical.

type pdfText struct {
	Page     int
	Lines    []string
	Readable bool // false for pages with no extractable text (scan pages, missing streams)
	Partial  bool // at least one content stream of this page failed to decode
}

// maxDocPages bounds the page tree walk.
const maxDocPages = maxDocLinesMax * 10

// pdfDoc is the outcome of walking a PDF's page tree. Only pages[0:confirmed]
// have provable physical page numbers; when the walk stops at a span whose
// page count cannot be proven (unresolvable or cyclic kid ref, depth overflow,
// node without Kids), everything from confirmed+1 on is a locating gap, not a
// guessed number.
type pdfDoc struct {
	pages     []pdfText
	declared  int  // page count declared by the page tree root /Count; 0 when unknown
	confirmed int  // number of pages with provable physical numbers
	truncated bool // scan limits or unprovable spans cut the walk short
}

func readPDF(name string, data []byte, loc DocLoc) (docSnippet, error) {
	doc, _ := pdfPages(data)
	if len(doc.pages) == 0 {
		return docSnippet{}, fmt.Errorf("%s 未能按页树解析出任何页（可能已加密、页对象在未解析的对象流中或文件受损），未读全部内容", name)
	}
	confirmed := doc.confirmed
	totalN := doc.declared
	if totalN < confirmed {
		totalN = confirmed
	}
	unreadable, partialPages := 0, 0
	for _, p := range doc.pages {
		if !p.Readable {
			unreadable++
		}
		if p.Partial {
			partialPages++
		}
	}
	total := fmt.Sprintf("%d 页", totalN)
	if unreadable > 0 {
		total += fmt.Sprintf("，其中 %d 页无可提取文本（如扫描页）", unreadable)
	}
	if partialPages > 0 {
		total += fmt.Sprintf("，其中 %d 页部分内容流未解码", partialPages)
	}
	gapNote := ""
	if confirmed < totalN {
		if doc.declared > 0 {
			gapNote = fmt.Sprintf("；第 %d–%d 页页码无法确认，未读", confirmed+1, totalN)
		} else {
			gapNote = fmt.Sprintf("；第 %d 页起页码无法确认，未读", confirmed+1)
		}
		total += gapNote
	} else if doc.truncated {
		total += "（部分内容超出解析上限，未读）"
	}
	if loc.Page > totalN {
		return docSnippet{}, fmt.Errorf("%s 共 %d 页，没有第 %d 页", name, totalN, loc.Page)
	}
	if loc.Page > confirmed {
		return docSnippet{}, fmt.Errorf("%s 第 %d 页起的页码无法按页树确认（该处页树不可解析或超出解析上限）%s，未读第 %d 页", name, confirmed+1, gapNote, loc.Page)
	}
	if loc.Page > 0 {
		p := doc.pages[loc.Page-1]
		if !p.Readable {
			if p.Partial {
				return docSnippet{}, fmt.Errorf("%s 第 %d 页的内容流无法解码（可能超出解析上限或已损坏），未读该页内容", name, loc.Page)
			}
			return docSnippet{}, fmt.Errorf("%s 第 %d 页无可提取文本（可能为扫描页），未读该页内容", name, loc.Page)
		}
		pageTotal := total
		if p.Partial {
			pageTotal += "，本页部分内容流未解码，本页内容可能不全"
		}
		lines := p.Lines
		start, n := anchorRange(loc.Paragraph, loc.Count, len(lines))
		out := boundedLines(lines[start-1 : start-1+n])
		return docSnippet{
			body:    out,
			covered: fmt.Sprintf("第 %d 页第 %d–%d 行", loc.Page, start, start+n-1),
			total:   pageTotal,
			partial: unreadable > 0 || p.Partial || len(doc.pages) > 1 || start > 1 || start-1+n < len(lines) || strings.Contains(out, "此后内容未读") || doc.truncated,
		}, nil
	}
	var lines []string
	for _, p := range doc.pages {
		lines = append(lines, p.Lines...)
	}
	start, n := anchorRange(loc.Paragraph, loc.Count, len(lines))
	out := boundedLines(lines[start-1 : start-1+n])
	return docSnippet{
		body:    out,
		covered: fmt.Sprintf("全文第 %d–%d 行", start, start+n-1),
		total:   total,
		partial: unreadable > 0 || partialPages > 0 || start > 1 || start-1+n < len(lines) || strings.Contains(out, "此后内容未读") || doc.truncated,
	}, nil
}

var (
	pdfStreamRe   = regexp.MustCompile(`(?s)stream\r?\n?(.*?)endstream`)
	pdfObjRe      = regexp.MustCompile(`(?s)(\d+)\s+\d+\s+obj\b(.*?)endobj`)
	pdfRootRe     = regexp.MustCompile(`/Root\s+(\d+)\s+\d+\s+R`)
	pdfPagesRefRe = regexp.MustCompile(`/Pages\s+(\d+)\s+\d+\s+R`)
	pdfCountRe    = regexp.MustCompile(`/Count\s+(\d+)`)
	pdfKidsRe     = regexp.MustCompile(`/Kids\s*\[([^\]]*)\]`)
	pdfRefRe      = regexp.MustCompile(`(\d+)\s+\d+\s+R`)
	pdfContsArrRe = regexp.MustCompile(`/Contents\s*\[([^\]]*)\]`)
	pdfContsRe    = regexp.MustCompile(`/Contents\s+(\d+)\s+\d+\s+R`)
)

// pdfPages walks the document's page tree (Catalog → Pages → Kids) so each
// extracted text block is bound to its physical page number. A span whose
// page count cannot be proven (unresolvable or cyclic kid ref, depth
// overflow, node without Kids) ends the walk: pages before it keep their
// confirmed numbers and everything after it is reported as a locating gap
// rather than a guessed number. Decompression shares one cumulative budget.
func pdfPages(data []byte) (doc pdfDoc, truncated bool) {
	if len(data) > maxDocScan {
		data = data[:maxDocScan]
		doc.truncated = true
	}
	objs := map[int][]byte{}
	for _, m := range pdfObjRe.FindAllSubmatchIndex(data, -1) {
		num := atoi(string(data[m[2]:m[3]]))
		objs[num] = data[m[4]:m[5]]
	}
	root := 0
	if m := pdfRootRe.FindSubmatch(data); m != nil {
		root = atoi(pdfNum(m[1]))
	}
	catBody, ok := objs[root]
	if !ok || !bytes.Contains(catBody, []byte("/Catalog")) {
		// xref-stream files carry /Root in a binary stream dict; fall back to
		// locating the catalog object directly.
		catBody, ok = findObject(objs, "/Catalog")
	}
	if !ok {
		return doc, doc.truncated
	}
	m := pdfPagesRefRe.FindSubmatch(catBody)
	if m == nil {
		return doc, doc.truncated
	}
	treeRef := atoi(pdfNum(m[1]))
	treeBody, ok := objs[treeRef]
	if !ok {
		return doc, doc.truncated
	}
	if cm := pdfCountRe.FindSubmatch(treeBody); cm != nil {
		doc.declared = atoi(pdfNum(cm[1]))
	}
	budget := maxDocScan
	if !pdfWalk(objs, treeRef, map[int]bool{}, 0, &budget, &doc) {
		doc.truncated = true
	}
	doc.confirmed = len(doc.pages)
	return doc, doc.truncated
}

var pdfNumRe = regexp.MustCompile(`\d+`)

func pdfNum(b []byte) string { return string(pdfNumRe.Find(b)) }

func findObject(objs map[int][]byte, marker string) ([]byte, bool) {
	for n, body := range objs {
		_ = n
		if bytes.Contains(body, []byte(marker)) {
			return body, true
		}
	}
	return nil, false
}

// pdfWalk visits a page-tree node in physical order, depth-bounded and
// cycle-guarded. It returns false once the page count of a remaining span
// cannot be proven: pages already collected keep their confirmed numbers and
// the caller must not number anything after this point.
func pdfWalk(objs map[int][]byte, ref int, visited map[int]bool, depth int, budget *int, doc *pdfDoc) bool {
	if visited[ref] || depth > 32 || len(doc.pages) >= maxDocPages {
		return false
	}
	visited[ref] = true
	body, ok := objs[ref]
	if !ok {
		return false
	}
	if bytes.Contains(body, []byte("/Pages")) {
		km := pdfKidsRe.FindSubmatch(body)
		if km == nil {
			return false
		}
		for _, rm := range pdfRefRe.FindAllSubmatch(km[1], -1) {
			if !pdfWalk(objs, atoi(pdfNum(rm[1])), visited, depth+1, budget, doc) {
				return false
			}
			if len(doc.pages) >= maxDocPages {
				return false
			}
		}
		return true
	}
	lines, partial := pdfPageLines(objs, body, budget)
	doc.pages = append(doc.pages, pdfText{Page: len(doc.pages) + 1, Lines: lines, Readable: len(lines) > 0, Partial: partial})
	return true
}

// pdfPageLines concatenates, in order, the text extracted from every content
// stream the page references (a single /Contents ref or an array of them).
// The first stream that fails to decode ends the page's extraction: the
// decoded prefix is kept, the rest of the page is a gap, and the page is
// marked partial without discarding what was already decoded.
func pdfPageLines(objs map[int][]byte, body []byte, budget *int) (lines []string, partial bool) {
	var refs []int
	if am := pdfContsArrRe.FindSubmatch(body); am != nil {
		for _, rm := range pdfRefRe.FindAllSubmatch(am[1], -1) {
			refs = append(refs, atoi(pdfNum(rm[1])))
		}
	} else if m := pdfContsRe.FindSubmatch(body); m != nil {
		refs = append(refs, atoi(pdfNum(m[1])))
	}
	if len(refs) == 0 {
		return nil, false
	}
	for _, ref := range refs {
		cb, ok := objs[ref]
		if !ok {
			return lines, true
		}
		content, ok := pdfStreamBody(cb, budget)
		if !ok {
			return lines, true
		}
		lines = append(lines, pdfTextLines(content)...)
	}
	return lines, false
}

// pdfStreamBody pulls the stream payload out of an object and decompresses it
// when it is not plain text operators. The cumulative decode budget bounds
// the total bytes all streams of the document may occupy; a stream that
// would exceed it fails rather than starving later pages.
func pdfStreamBody(body []byte, budget *int) ([]byte, bool) {
	m := pdfStreamRe.FindSubmatchIndex(body)
	if m == nil {
		return nil, false
	}
	raw := body[m[2]:m[3]]
	if looksTextOps(raw) {
		if len(raw) > *budget {
			*budget = 0
			return nil, false
		}
		*budget -= len(raw)
		return raw, true
	}
	if *budget <= 0 {
		return nil, false
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(zr, int64(*budget)+1))
	if err != nil || !looksTextOps(b) || len(b) > *budget {
		return nil, false
	}
	*budget -= len(b)
	return b, true
}

func looksTextOps(b []byte) bool {
	return bytes.Contains(b, []byte("Tj")) || bytes.Contains(b, []byte("TJ"))
}

// pdfTextLines walks the content stream in order: each shown string appends to
// the current line, and each line-break operator (T*, Td, TD, ET) ends it. The
// result is an approximation of visible lines, not typeset layout.
type pdfEvent struct {
	at  int
	str string
	brk bool
}

func pdfTextLines(content []byte) []string {
	var events []pdfEvent
	for _, m := range pdfStrRe.FindAllSubmatchIndex(content, -1) {
		events = append(events, pdfEvent{at: m[0], str: pdfUnescape(content[m[0]:m[1]])})
	}
	for _, re := range []*regexp.Regexp{pdfTStarRe, pdfTdRe, pdfETRe} {
		for _, m := range re.FindAllIndex(content, -1) {
			events = append(events, pdfEvent{at: m[0], brk: true})
		}
	}
	sortEvents(events)
	var lines []string
	var cur strings.Builder
	for _, e := range events {
		if e.brk {
			if cur.Len() > 0 {
				lines = append(lines, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteString(e.str)
	}
	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}
	return lines
}

func sortEvents(events []pdfEvent) {
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && events[j].at < events[j-1].at; j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}

var (
	pdfStrRe   = regexp.MustCompile(`\((?:\\.|[^\\()])*\)|<[0-9A-Fa-f\s]*>`)
	pdfTStarRe = regexp.MustCompile(`T\*`)
	pdfTdRe    = regexp.MustCompile(`(?m)(?:^|[\s\)])T[dD]`)
	pdfETRe    = regexp.MustCompile(`(?m)(?:^|[\s\)])ET`)
)

func pdfUnescape(tok []byte) string {
	if tok[0] == '<' {
		hexed := regexp.MustCompile(`[0-9A-Fa-f]{2}`).FindAllString(string(tok[1:bytes.LastIndexByte(tok, '>')]), -1)
		out := make([]byte, 0, len(hexed))
		for _, h := range hexed {
			v, _ := strconv.ParseUint(h, 16, 8)
			out = append(out, byte(v))
		}
		return strings.TrimRight(string(out), "\x00")
	}
	s := string(tok[1 : len(tok)-1])
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b', 'f':
		default:
			if s[i] >= '0' && s[i] <= '7' {
				v := int(s[i] - '0')
				for j := 0; j < 2 && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '7'; j++ {
					i++
					v = v*8 + int(s[i]-'0')
				}
				if v < 256 {
					b.WriteByte(byte(v))
				}
			} else {
				b.WriteByte(s[i])
			}
		}
	}
	return b.String()
}

// readOffice dispatches zip containers to Word or spreadsheet reading by
// content layout, so a mislabeled extension still reads correctly.
func readOffice(name string, data []byte, loc DocLoc) (docSnippet, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return docSnippet{}, fmt.Errorf("%s 文件受损，压缩容器无法解析", name)
	}
	hasDocx, hasXlsx := false, false
	for _, f := range zr.File {
		switch {
		case f.Name == "word/document.xml":
			hasDocx = true
		case f.Name == "xl/workbook.xml" || f.Name == "xl/sharedStrings.xml" || strings.HasPrefix(f.Name, "xl/worksheets/"):
			hasXlsx = true
		}
	}
	switch {
	case hasDocx:
		return readDocx(name, data, loc.Paragraph, loc.Count)
	case hasXlsx:
		return readXlsx(name, data, loc)
	default:
		return docSnippet{}, fmt.Errorf("%s 的压缩容器中没有可解析的文档结构", name)
	}
}
