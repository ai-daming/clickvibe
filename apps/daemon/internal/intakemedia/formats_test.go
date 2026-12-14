package intakemedia

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func buildZip(test *testing.T, entries map[string]string) []byte {
	test.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, content := range entries {
		entry, err := writer.Create(name)
		if err != nil {
			test.Fatalf("zip entry %s: %v", name, err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			test.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		test.Fatalf("zip close: %v", err)
	}
	return buffer.Bytes()
}

func installPDFStubs(test *testing.T, directory string, totalPages string) {
	test.Helper()
	pdftotextBody := `start=1
end=999999
while [ "$#" -gt 0 ]; do
  case "$1" in
  -f) start="$2"; shift 2 ;;
  -l) end="$2"; shift 2 ;;
  *) shift ;;
  esac
done
page=1
first=1
while [ "$page" -le 3 ]; do
  if [ "$page" -ge "$start" ] && [ "$page" -le "$end" ]; then
    if [ "$first" -eq 0 ]; then printf '\f'; fi
    first=0
    if [ "$page" -eq 1 ]; then printf 'alpha text\n'; fi
    if [ "$page" -eq 3 ]; then printf 'gamma text\n'; fi
  fi
  page=$((page + 1))
done
`
	stubTool(test, directory, "pdftotext", pdftotextBody)
	stubTool(test, directory, "pdfinfo", "printf 'Title:  sample\\nPages:  "+totalPages+"\\n'\n")
}

func TestReadPDFAnnotatesPages(test *testing.T) {
	directory := test.TempDir()
	installPDFStubs(test, directory, "3")
	test.Setenv("PATH", directory)
	full := writeFile(test, directory, "report.pdf", []byte("%PDF-1.4\nsample"))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindPDF || result.MIME != mimePDF {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if !strings.Contains(result.Text, "[page 1]\nalpha text") || !strings.Contains(result.Text, "[page 3]\ngamma text") {
		test.Fatalf("text %q", result.Text)
	}
	if len(result.Unread) != 1 || result.Unread[0] != "page 2 has no text" || !result.Partial {
		test.Fatalf("unread %v partial %v", result.Unread, result.Partial)
	}
	if result.Locator != "report.pdf#pages=1-3" {
		test.Fatalf("locator %q", result.Locator)
	}
}

func TestReadPDFWindowMarksUnreadRanges(test *testing.T) {
	directory := test.TempDir()
	installPDFStubs(test, directory, "3")
	test.Setenv("PATH", directory)
	full := writeFile(test, directory, "report.pdf", []byte("%PDF-1.4\nsample"))
	result, err := Read(context.Background(), full, Query{Page: 2, EndPage: 3}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if !strings.Contains(result.Text, "gamma text") || strings.Contains(result.Text, "alpha text") {
		test.Fatalf("text %q", result.Text)
	}
	joined := strings.Join(result.Unread, " | ")
	if !strings.Contains(joined, "page 2 has no text") || !strings.Contains(joined, "pages 1-1") || !result.Partial {
		test.Fatalf("unread %v partial %v", result.Unread, result.Partial)
	}
	if result.Locator != "report.pdf#pages=2-3" {
		test.Fatalf("locator %q", result.Locator)
	}
}

func TestReadPDFSinglePageSelection(test *testing.T) {
	directory := test.TempDir()
	installPDFStubs(test, directory, "3")
	test.Setenv("PATH", directory)
	full := writeFile(test, directory, "report.pdf", []byte("%PDF-1.4\nsample"))
	result, err := Read(context.Background(), full, Query{Page: 3}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if !strings.Contains(result.Text, "gamma text") || strings.Contains(result.Text, "alpha text") {
		test.Fatalf("text %q", result.Text)
	}
	if result.Locator != "report.pdf#pages=3-3" || !result.Partial || !strings.Contains(strings.Join(result.Unread, "|"), "pages 1-2") {
		test.Fatalf("locator %q unread %v partial %v", result.Locator, result.Unread, result.Partial)
	}
}

func TestReadPDFTextlessPageFallsBackToRender(test *testing.T) {
	directory := test.TempDir()
	installPDFStubs(test, directory, "3")
	renderBody := `arguments="$*"
printf '%s\n' "$arguments" > "${0%/*}/pdftoppm_args.txt"
for last do :; done
if [ "$last" = "-" ]; then
  printf 'stdout dash argument leaked\n' >&2
  exit 6
fi
case "$arguments" in
  *-scale-to\ 2048*) cat "${0%/*}/render.png" ;;
  *) printf 'missing scale-to limit\n' >&2; exit 7 ;;
esac
`
	stubTool(test, directory, "pdftoppm", renderBody)
	writeFile(test, directory, "render.png", solidPNG(test, 3, 2, uniformColor))
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "report.pdf", []byte("%PDF-1.4\nsample"))
	result, err := Read(context.Background(), full, Query{Page: 2}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindPDF || result.MIME != mimePNG {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	decoded, err := png.Decode(bytes.NewReader(result.Data))
	if err != nil {
		test.Fatalf("render not a real png: %v", err)
	}
	if decoded.Bounds().Dx() != 3 || decoded.Bounds().Dy() != 2 {
		test.Fatalf("render bounds %v", decoded.Bounds())
	}
	if result.Locator != "report.pdf#page=2" || !result.Partial {
		test.Fatalf("locator %q partial %v", result.Locator, result.Partial)
	}
	if !strings.Contains(strings.Join(result.Unread, "|"), "no text layer") {
		test.Fatalf("unread %v", result.Unread)
	}
	argsRaw, argsErr := os.ReadFile(filepath.Join(directory, "pdftoppm_args.txt"))
	if argsErr != nil {
		test.Fatalf("read pdftoppm args: %v", argsErr)
	}
	argsFields := strings.Fields(string(argsRaw))
	lastArgument := ""
	if len(argsFields) > 0 {
		lastArgument = argsFields[len(argsFields)-1]
	}
	if lastArgument != full || !slices.Contains(argsFields, "-scale-to") || !slices.Contains(argsFields, "2048") {
		test.Fatalf("pdftoppm args %q", string(argsRaw))
	}
	joinedUnread := strings.Join(result.Unread, "|")
	if !strings.Contains(joinedUnread, "pages 1-1") || !strings.Contains(joinedUnread, "pages 3-3") {
		test.Fatalf("unread must list the other pages: %v", result.Unread)
	}
}

func TestReadPDFMissingToolFails(test *testing.T) {
	directory := test.TempDir()
	test.Setenv("PATH", directory)
	full := writeFile(test, directory, "report.pdf", []byte("%PDF-1.4\nsample"))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "pdf-extract")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "pdftotext not available") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadPDFWindowTooLargeFails(test *testing.T) {
	directory := test.TempDir()
	installPDFStubs(test, directory, "20000")
	test.Setenv("PATH", directory)
	full := writeFile(test, directory, "report.pdf", []byte("%PDF-1.4\nsample"))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "query")
}

func TestReadDOCXParagraphsNumberingKeepsEmpty(test *testing.T) {
	directory := test.TempDir()
	document := `<?xml version="1.0"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
<w:p><w:r><w:t>first</w:t></w:r></w:p>
<w:p><w:r><w:t></w:t></w:r></w:p>
<w:p><w:r><w:t>third</w:t></w:r></w:p>
</w:body></w:document>`
	full := writeFile(test, directory, "doc.docx", buildZip(test, map[string]string{
		"[Content_Types].xml": `<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>`,
		"word/document.xml":   document,
	}))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindDOCX {
		test.Fatalf("kind %s", result.Kind)
	}
	if result.Text != "first\n\nthird" {
		test.Fatalf("text %q", result.Text)
	}
	if result.Locator != "doc.docx#paras=1-3" || result.Partial {
		test.Fatalf("locator %q partial %v", result.Locator, result.Partial)
	}
	windowed, err := Read(context.Background(), full, Query{StartLine: 3, EndLine: 3}, Options{})
	if err != nil {
		test.Fatalf("windowed read: %v", err)
	}
	if windowed.Text != "third" || windowed.Locator != "doc.docx#paras=3-3" || !windowed.Partial || windowed.Unread[0] != "paragraphs 1-2" {
		test.Fatalf("windowed text %q locator %q unread %v", windowed.Text, windowed.Locator, windowed.Unread)
	}
}

func xlsxEntries(sheet1 string) map[string]string {
	return map[string]string{
		"xl/workbook.xml": `<?xml version="1.0"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<sheets>
<sheet name="Sheet1" sheetId="1" r:id="rId1"/>
<sheet name="Data" sheetId="2" r:id="rId2"/>
</sheets>
</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/>
</Relationships>`,
		"xl/sharedStrings.xml": `<?xml version="1.0"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="1" uniqueCount="1">
<si><t>Total</t></si>
</sst>`,
		"xl/worksheets/sheet1.xml": sheet1,
		"xl/worksheets/sheet2.xml": `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="2"><c r="B2"><v>9</v></c></row></sheetData></worksheet>`,
	}
}

const xlsxSheet1 = `<?xml version="1.0"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
<sheetData>
<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1"><v>7</v></c></row>
<row r="2"><c r="B2"><v>42</v></c></row>
<row r="3"><c r="C3"><v>3.5</v></c></row>
<row r="4"><c r="D4" t="inlineStr"><is><r><t>ri</t></r><r><t>ch</t></r></is></c></row>
</sheetData>
</worksheet>`

func TestReadXLSXSheetsCellsRangesAndOtherSheetsUnread(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "book.xlsx", buildZip(test, xlsxEntries(xlsxSheet1)))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindXLSX || result.MIME != mimeXLSX {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	want := "A1\tTotal\nB1\t7\nB2\t42\nC3\t3.5\nD4\trich"
	if result.Text != want {
		test.Fatalf("text %q, want %q", result.Text, want)
	}
	if result.Locator != "book.xlsx#Sheet1!A1:D4" {
		test.Fatalf("locator %q", result.Locator)
	}
	if !result.Partial || !strings.Contains(strings.Join(result.Unread, "|"), "Data") {
		test.Fatalf("unread must mention the other sheet: %v", result.Unread)
	}
	ranged, err := Read(context.Background(), full, Query{Sheet: "Data", Range: "B2:B2"}, Options{})
	if err != nil {
		test.Fatalf("range read: %v", err)
	}
	if ranged.Text != "B2\t9" || ranged.Locator != "book.xlsx#Data!B2:B2" || !ranged.Partial {
		test.Fatalf("text %q locator %q partial %v", ranged.Text, ranged.Locator, ranged.Partial)
	}
	_, err = Read(context.Background(), full, Query{Sheet: "Missing"}, Options{})
	expectPhase(test, err, "query")
}

func TestReadXLSXMissingSharedStringFails(test *testing.T) {
	directory := test.TempDir()
	sheet := strings.Replace(xlsxSheet1, "<v>0</v>", "<v>9</v>", 1)
	full := writeFile(test, directory, "book.xlsx", buildZip(test, xlsxEntries(sheet)))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "xlsx")
}

func TestReadXLSXCorruptXMLFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "book.xlsx", buildZip(test, xlsxEntries("<?xml version=\"1.0\"?><worksheet><sheetData><broken")))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "xlsx")
}

func TestReadXLSXCorruptRelationshipsFailsWithPhase(test *testing.T) {
	directory := test.TempDir()
	entries := xlsxEntries(xlsxSheet1)
	entries["xl/_rels/workbook.xml.rels"] = "<?xml version=\"1.0\"?><Relationships><Relationship"
	full := writeFile(test, directory, "book.xlsx", buildZip(test, entries))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "xlsx")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || mediaErr.Cause == "" {
		test.Fatalf("cause %v", err)
	}
}

func TestReadXLSXCellRefBoundsRejected(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "book.xlsx", buildZip(test, xlsxEntries(xlsxSheet1)))
	_, err := Read(context.Background(), full, Query{Range: "XFE1:XFE2"}, Options{})
	expectPhase(test, err, "query")
}

func TestReadCSVRangeAndUnread(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "table.csv", []byte("a,b,c\n1,2,3\n4,5,6\n7,8,9\n"))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindCSV || result.Text != "a\tb\tc\n1\t2\t3\n4\t5\t6\n7\t8\t9" {
		test.Fatalf("kind=%s text %q", result.Kind, result.Text)
	}
	if result.Locator != "table.csv#rows=1-4" || result.Partial {
		test.Fatalf("locator %q partial %v", result.Locator, result.Partial)
	}
	ranged, err := Read(context.Background(), full, Query{Range: "A2:B3"}, Options{})
	if err != nil {
		test.Fatalf("range read: %v", err)
	}
	if ranged.Text != "1\t2\n4\t5" {
		test.Fatalf("range text %q", ranged.Text)
	}
	if ranged.Locator != "table.csv#A2:B3" || !ranged.Partial {
		test.Fatalf("locator %q partial %v", ranged.Locator, ranged.Partial)
	}
	joined := strings.Join(ranged.Unread, " | ")
	for _, expected := range []string{"rows 1-1", "rows 4-4", "columns"} {
		if !strings.Contains(joined, expected) {
			test.Fatalf("unread %v missing %q", ranged.Unread, expected)
		}
	}
}

func TestReadCSVStopsAtBudgetWithoutSkippingRows(test *testing.T) {
	directory := test.TempDir()
	rows := make([]string, 0, 4001)
	rows = append(rows, "header")
	for index := 0; index < 4000; index++ {
		rows = append(rows, fmt.Sprintf("%d,%s-%04d", index, strings.Repeat("q", 580), index))
	}
	full := writeFile(test, directory, "flood.csv", []byte(strings.Join(rows, "\n")))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if !result.Partial || !strings.Contains(strings.Join(result.Unread, "|"), "exceed the output limit") {
		test.Fatalf("partial=%v unread=%v", result.Partial, result.Unread)
	}
	lines := strings.Split(result.Text, "\n")
	if lines[0] != "header" {
		test.Fatalf("text must start at the first row: %q", result.Locator)
	}
	for lineIndex := 1; lineIndex < len(lines); lineIndex++ {
		if !strings.HasPrefix(lines[lineIndex], fmt.Sprintf("%d\t", lineIndex-1)) {
			test.Fatalf("rows are not contiguous at line %d: %q", lineIndex, result.Locator)
		}
	}
	if len(lines) < 2 || !strings.Contains(result.Locator, fmt.Sprintf("rows=1-%d", len(lines))) {
		test.Fatalf("locator %q does not match %d emitted lines", result.Locator, len(lines))
	}
}

func TestReadCSVRangeStartBeyondColumnsFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "table.csv", []byte("a,b\n1,2\n"))
	_, err := Read(context.Background(), full, Query{Range: "C1:D2"}, Options{})
	expectPhase(test, err, "csv")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "beyond the available columns") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadCSVWideRangeClipsToActualColumns(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "table.csv", []byte("a,b\n1,2\n"))
	result, err := Read(context.Background(), full, Query{Range: "A1:D2"}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Text != "a\tb\n1\t2" {
		test.Fatalf("text %q", result.Text)
	}
	if !strings.Contains(strings.Join(result.Unread, "|"), "columns beyond B") {
		test.Fatalf("unread %v", result.Unread)
	}
}

func TestParseCellRefRejectsLongColumnNames(test *testing.T) {
	for _, reference := range []string{"AAAAA1", "ZZZZZZZZZZ1", "AAAAAAAAAAAAAAAAAAAAAAAA1", "QQQQQQQQQQQQQQQQQQQQ99999999999999999999"} {
		col, row, ok := parseCellRef(reference)
		if ok || col != 0 || row != 0 {
			test.Fatalf("parseCellRef(%q) = (%d, %d, %v), want rejection", reference, col, row, ok)
		}
	}
}

func TestReadCSVLastColumnRangeMarksUnreadAndPartial(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "table.csv", []byte("a,b\n1,2\n"))
	result, err := Read(context.Background(), full, Query{Range: "B1:B2"}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Text != "b\n2" || result.Locator != "table.csv#B1:B2" {
		test.Fatalf("text %q locator %q", result.Text, result.Locator)
	}
	if !result.Partial || !strings.Contains(strings.Join(result.Unread, "|"), "A") {
		test.Fatalf("partial=%v unread=%v", result.Partial, result.Unread)
	}
}

func TestReadCSVTruncationNamesRemainingRows(test *testing.T) {
	directory := test.TempDir()
	var content bytes.Buffer
	for index := 0; index < 4096; index++ {
		content.WriteString(strings.Repeat("p", 512))
		content.WriteString(fmt.Sprintf(",%d\n", index))
	}
	full := writeFile(test, directory, "wide.csv", content.Bytes())
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	joined := strings.Join(result.Unread, "|")
	if !result.Partial || !strings.Contains(joined, "and later exceed the output limit") {
		test.Fatalf("partial=%v unread=%v", result.Partial, result.Unread)
	}
	if strings.Contains(joined, "-0") {
		test.Fatalf("unread names an empty tail range: %v", result.Unread)
	}
}

func TestReadTextKeepsLeadingBlanksAndBoundsLines(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "run.log", []byte("l1\n\n  padded\nl4\n"))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindText || result.Text != "l1\n\n  padded\nl4" {
		test.Fatalf("kind=%s text %q", result.Kind, result.Text)
	}
	if result.Locator != "run.log#L1-4" || result.Partial {
		test.Fatalf("locator %q partial %v", result.Locator, result.Partial)
	}
	blankFirst := writeFile(test, directory, "blank.log", []byte("\nsecond\n"))
	blankResult, blankErr := Read(context.Background(), blankFirst, Query{}, Options{})
	if blankErr != nil {
		test.Fatalf("blank read: %v", blankErr)
	}
	if blankResult.Text != "\nsecond" || blankResult.Locator != "blank.log#L1-2" {
		test.Fatalf("text %q locator %q", blankResult.Text, blankResult.Locator)
	}
	oversized := writeFile(test, directory, "flood.log", []byte(strings.Repeat("x\n", maxLines+1)))
	flooded, err := Read(context.Background(), oversized, Query{}, Options{})
	if err != nil {
		test.Fatalf("flooded read: %v", err)
	}
	if !flooded.Partial || !strings.Contains(strings.Join(flooded.Unread, "|"), "line limit") {
		test.Fatalf("partial=%v unread=%v", flooded.Partial, flooded.Unread)
	}
}

func TestDetectHashNameUsesContentTypeAndFragment(test *testing.T) {
	directory := test.TempDir()
	markdown := writeFile(test, directory, "9f2c1d", []byte("# Title\n\nbody text"))
	markdownResult, markdownErr := Read(context.Background(), markdown, Query{ContentType: "text/markdown"}, Options{})
	if markdownErr != nil {
		test.Fatalf("markdown read: %v", markdownErr)
	}
	if markdownResult.Kind != KindMarkdown {
		test.Fatalf("kind %s", markdownResult.Kind)
	}
	page := writeFile(test, directory, "b41aa2", []byte("<p>visible</p><script>if(a < b) alert(1)</script><p>end</p>"))
	pageResult, pageErr := Read(context.Background(), page, Query{Name: "report.html"}, Options{})
	if pageErr != nil {
		test.Fatalf("html read: %v", pageErr)
	}
	if pageResult.Kind != KindHTML || pageResult.Locator != "report.html#L1-2" || pageResult.Text != "visible\nend" {
		test.Fatalf("kind %s locator %q text %q", pageResult.Kind, pageResult.Locator, pageResult.Text)
	}
}

func TestReadEmptyTextFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "empty.txt", nil)
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "detect")
}

func TestReadTextRejectsInvalidUTF8(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "blob.bin", []byte{0xFF, 0xFE, 'a', 'b'})
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "detect")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(strings.ToLower(mediaErr.Cause), "utf-8") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadMarkdownWithTagsStaysMarkdown(test *testing.T) {
	directory := test.TempDir()
	content := []byte("# Notes\n\n<div>keepme</div>\n\n<script>dropme()</script>\n\n<html>\n")
	full := writeFile(test, directory, "notes.md", content)
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindMarkdown {
		test.Fatalf("kind %s", result.Kind)
	}
	if !strings.Contains(result.Text, "keepme") {
		test.Fatalf("text %q", result.Text)
	}
}

func TestReadHTMLVisibleContentOnly(test *testing.T) {
	directory := test.TempDir()
	page := `<!doctype html>
<html><head><title>Ignored title</title><style>.marker { color: red }</style></head>
	<body><script>alert("evil") if (a < b) { x }</script><p>after script</p><span data-size="2<4">tag attr text</span><p>Hello &amp; welcome</p><div hidden>secret</div><div>World<br>second line</div><table><tr><td>cell text</td></tr></table><!-- hidden --></body></html>`
	full := writeFile(test, directory, "page.html", []byte(page))
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindHTML || result.MIME != mimeHTML {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	want := "after script\ntag attr text\nHello & welcome\nWorld\nsecond line\ncell text"
	if result.Text != want {
		test.Fatalf("text %q, want %q", result.Text, want)
	}
	for _, forbidden := range []string{"evil", ".marker", "Ignored title", "secret"} {
		if strings.Contains(result.Text, forbidden) {
			test.Fatalf("text contains %q: %q", forbidden, result.Text)
		}
	}
	if result.Locator != "page.html#L1-6" || result.Partial {
		test.Fatalf("locator %q partial %v", result.Locator, result.Partial)
	}
}

func TestReadBinaryNULFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "blob.bin", []byte("ABC\x00DEF"))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "detect")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) {
		test.Fatalf("expected *Error, got %v", err)
	}
	if strings.Contains(mediaErr.Cause, "\n") || len([]rune(mediaErr.Cause)) > 240 {
		test.Fatalf("cause not bounded single-line: %q", mediaErr.Cause)
	}
	if strings.Contains(mediaErr.Cause, full) {
		test.Fatalf("cause leaks the media path: %q", mediaErr.Cause)
	}
}

func TestReadUnknownZipFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "pack.zip", buildZip(test, map[string]string{"readme.txt": "hi"}))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "detect")
}

func TestJSONWireFormatSnakeCase(test *testing.T) {
	queryBytes, err := json.Marshal(Query{Name: "clip", ContentType: "text/csv", EndPage: 2, StartMS: 5, Transcribe: true, Region: &Region{X: 1, Y: 2, Width: 3, Height: 4}})
	if err != nil {
		test.Fatalf("marshal query: %v", err)
	}
	queryJSON := string(queryBytes)
	for _, expected := range []string{`"name":"clip"`, `"content_type":"text/csv"`, `"end_page":2`, `"start_ms":5`, `"transcribe":true`, `"region":{"x":1,"y":2,"width":3,"height":4}`} {
		if !strings.Contains(queryJSON, expected) {
			test.Fatalf("query json %q missing %s", queryJSON, expected)
		}
	}
	segmentBytes, err := json.Marshal(Segment{StartMS: 1, EndMS: 2, Text: "a", Unclear: true})
	if err != nil {
		test.Fatalf("marshal segment: %v", err)
	}
	if !strings.Contains(string(segmentBytes), `"start_ms":1,"end_ms":2`) || !strings.Contains(string(segmentBytes), `"unclear":true`) {
		test.Fatalf("segment json %q", string(segmentBytes))
	}
	optionsBytes, err := json.Marshal(Options{TranscribeCommand: []string{"run"}, Timeout: 2 * time.Second})
	if err != nil {
		test.Fatalf("marshal options: %v", err)
	}
	if !strings.Contains(string(optionsBytes), `"transcribe_command":["run"]`) || !strings.Contains(string(optionsBytes), `"timeout":2000000000`) {
		test.Fatalf("options json %q", string(optionsBytes))
	}
	var decoded Result
	wire := `{"kind":"pdf","locator":"a#pages=1-2","text":"t","mime":"application/pdf","data":"aGk=","segments":[{"start_ms":0,"end_ms":9,"text":"s","unclear":true}],"partial":true,"unread":["page 3"]}`
	if err := json.Unmarshal([]byte(wire), &decoded); err != nil {
		test.Fatalf("unmarshal result: %v", err)
	}
	if decoded.Kind != KindPDF || string(decoded.Data) != "hi" || !decoded.Partial {
		test.Fatalf("decoded %v", decoded)
	}
	if len(decoded.Segments) != 1 || decoded.Segments[0].EndMS != 9 || !decoded.Segments[0].Unclear {
		test.Fatalf("decoded segments %v", decoded.Segments)
	}
	if len(decoded.Unread) != 1 || decoded.Unread[0] != "page 3" {
		test.Fatalf("decoded unread %v", decoded.Unread)
	}
}
