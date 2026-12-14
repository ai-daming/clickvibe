package intakemedia

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

var errMissingEntry = errors.New("missing zip entry")

func readDOCX(data []byte, query Query, name string) (Result, error) {
	paragraphs, err := docxParagraphs(data)
	if err != nil {
		return Result{}, err
	}
	return windowLines(paragraphs, query, name, KindDOCX, mimeDOCX, "paras=", "paragraphs", "docx")
}

func docxParagraphs(data []byte) ([]string, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, &Error{Phase: "docx", Cause: sanitize(err.Error())}
	}
	entryData, entryErr := readDocxEntry(reader)
	if entryErr != nil {
		return nil, entryErr
	}
	decoder := xml.NewDecoder(bytes.NewReader(entryData))
	var paragraphs []string
	var current strings.Builder
	inText := false
	for {
		token, tokenErr := decoder.Token()
		if tokenErr == io.EOF {
			break
		}
		if tokenErr != nil {
			return nil, &Error{Phase: "docx", Cause: sanitize(tokenErr.Error())}
		}
		switch element := token.(type) {
		case xml.StartElement:
			if isWordTag(element.Name, "p") {
				current.Reset()
			} else if isWordTag(element.Name, "t") {
				inText = true
			}
		case xml.CharData:
			if inText {
				current.Write(element)
			}
		case xml.EndElement:
			if isWordTag(element.Name, "t") {
				inText = false
			} else if isWordTag(element.Name, "p") {
				paragraphs = append(paragraphs, strings.TrimRight(current.String(), " \t"))
				current.Reset()
			}
		}
	}
	return paragraphs, nil
}

func readDocxEntry(reader *zip.Reader) ([]byte, error) {
	for _, entry := range reader.File {
		if entry.Name != "word/document.xml" {
			continue
		}
		if entry.UncompressedSize64 > maxZipEntryBytes {
			return nil, &Error{Phase: "docx", Cause: fmt.Sprintf("document.xml exceeds %d bytes", maxZipEntryBytes)}
		}
		opened, openErr := entry.Open()
		if openErr != nil {
			return nil, &Error{Phase: "docx", Cause: sanitize(openErr.Error())}
		}
		content, readErr := io.ReadAll(io.LimitReader(opened, maxZipEntryBytes+1))
		closeErr := opened.Close()
		if readErr != nil {
			return nil, &Error{Phase: "docx", Cause: sanitize(readErr.Error())}
		}
		if closeErr != nil {
			return nil, &Error{Phase: "docx", Cause: sanitize(closeErr.Error())}
		}
		if int64(len(content)) > maxZipEntryBytes {
			return nil, &Error{Phase: "docx", Cause: fmt.Sprintf("document.xml exceeds %d bytes", maxZipEntryBytes)}
		}
		return content, nil
	}
	return nil, &Error{Phase: "docx", Cause: "missing word/document.xml"}
}

func isWordTag(name xml.Name, local string) bool {
	if name.Local != local {
		return false
	}
	return name.Space == "" || name.Space == "w" || strings.Contains(name.Space, "wordprocessingml")
}

type sheetRef struct {
	Name           string
	RelationshipID string
}

type sheetCell struct {
	Col   int
	Row   int
	Value string
}

func readXLSX(data []byte, query Query, name string) (Result, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Result{}, &Error{Phase: "xlsx", Cause: sanitize(err.Error())}
	}
	workbookData, workbookErr := readZipEntry(reader, "xl/workbook.xml")
	if workbookErr != nil {
		return Result{}, workbookErr
	}
	relsData, relsErr := readZipEntry(reader, "xl/_rels/workbook.xml.rels")
	if relsErr != nil {
		if errors.Is(relsErr, errMissingEntry) {
			return Result{}, &Error{Phase: "xlsx", Cause: "missing required workbook relationships"}
		}
		return Result{}, relsErr
	}
	sheets, sheetsErr := parseWorkbookSheets(workbookData)
	if sheetsErr != nil {
		return Result{}, sheetsErr
	}
	if len(sheets) == 0 {
		return Result{}, &Error{Phase: "xlsx", Cause: "workbook lists no sheets"}
	}
	targets, relsParseErr := parseWorkbookRelationships(relsData)
	if relsParseErr != nil {
		return Result{}, relsParseErr
	}
	chosen := sheets[0]
	if query.Sheet != "" {
		found := false
		for _, candidate := range sheets {
			if candidate.Name == query.Sheet {
				chosen = candidate
				found = true
				break
			}
		}
		if !found {
			return Result{}, &Error{Phase: "query", Cause: fmt.Sprintf("sheet %q not found in workbook", query.Sheet)}
		}
	}
	target, ok := targets[chosen.RelationshipID]
	if !ok {
		return Result{}, &Error{Phase: "xlsx", Cause: fmt.Sprintf("sheet %q has no worksheet relationship", chosen.Name)}
	}
	var otherSheets []string
	for _, candidate := range sheets {
		if candidate.Name != chosen.Name {
			otherSheets = append(otherSheets, candidate.Name)
		}
	}
	sheetData, sheetErr := readZipEntry(reader, resolveSheetPath(target))
	if sheetErr != nil {
		if errors.Is(sheetErr, errMissingEntry) {
			return Result{}, &Error{Phase: "xlsx", Cause: "missing required worksheet entry"}
		}
		return Result{}, sheetErr
	}
	sharedData, sharedErr := readZipEntry(reader, "xl/sharedStrings.xml")
	if sharedErr != nil && !errors.Is(sharedErr, errMissingEntry) {
		return Result{}, sharedErr
	}
	var shared []string
	if sharedErr == nil {
		parsed, parseErr := parseSharedStrings(sharedData)
		if parseErr != nil {
			return Result{}, parseErr
		}
		shared = parsed
	}
	cells, cellsErr := parseSheetCells(sheetData, shared)
	if cellsErr != nil {
		return Result{}, cellsErr
	}
	if len(cells) == 0 {
		return Result{}, &Error{Phase: "xlsx", Cause: fmt.Sprintf("sheet %q has no cells", chosen.Name)}
	}
	usedLowCol, usedLowRow, usedHighCol, usedHighRow := usedCellBounds(cells)
	startCol, startRow := usedLowCol, usedLowRow
	endCol, endRow := usedHighCol, usedHighRow
	if query.Range != "" {
		rangeLowCol, rangeLowRow, rangeHighCol, rangeHighRow, rangeErr := parseCellRange(query.Range)
		if rangeErr != nil {
			return Result{}, &Error{Phase: "query", Cause: sanitize(rangeErr.Error())}
		}
		startCol, startRow, endCol, endRow = rangeLowCol, rangeLowRow, rangeHighCol, rangeHighRow
	}
	var text strings.Builder
	unread := make([]string, 0, 2)
	var selected []sheetCell
	cellCount := 0
	truncated := false
	for _, cell := range cells {
		if cell.Col < startCol || cell.Col > endCol || cell.Row < startRow || cell.Row > endRow {
			continue
		}
		line := columnName(cell.Col) + strconv.Itoa(cell.Row) + "\t" + cell.Value
		prospective := text.Len() + len(line)
		if text.Len() > 0 {
			prospective++
		}
		if prospective > maxTextBytes || cellCount >= maxCellCount {
			truncated = true
			break
		}
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(line)
		cellCount++
		selected = append(selected, cell)
	}
	if truncated {
		unread = append(unread, "remaining cells exceed the output or cell limit")
	}
	if query.Range != "" && (usedLowCol < startCol || usedLowRow < startRow || usedHighCol > endCol || usedHighRow > endRow) {
		unread = append(unread, fmt.Sprintf("cells outside %s%d:%s%d", columnName(startCol), startRow, columnName(endCol), endRow))
	}
	if cellCount == 0 {
		return Result{}, &Error{Phase: "xlsx", Cause: fmt.Sprintf("no cells in range %s%d:%s%d", columnName(startCol), startRow, columnName(endCol), endRow)}
	}
	if len(otherSheets) > 0 {
		shown := otherSheets
		if len(shown) > 8 {
			shown = shown[:8]
		}
		unread = append(unread, fmt.Sprintf("sheets not read: %s", strings.Join(shown, ", ")))
	}
	selectedLowCol, selectedLowRow, selectedHighCol, selectedHighRow := usedCellBounds(selected)
	return Result{
		Kind:    KindXLSX,
		MIME:    mimeXLSX,
		Text:    text.String(),
		Locator: fmt.Sprintf("%s#%s!%s%d:%s%d", name, chosen.Name, columnName(selectedLowCol), selectedLowRow, columnName(selectedHighCol), selectedHighRow),
		Unread:  unread,
		Partial: len(unread) > 0,
	}, nil
}

func readZipEntry(reader *zip.Reader, entryName string) ([]byte, error) {
	for _, entry := range reader.File {
		if entry.Name != entryName {
			continue
		}
		if entry.UncompressedSize64 > maxZipEntryBytes {
			return nil, &Error{Phase: "xlsx", Cause: fmt.Sprintf("workbook entry exceeds %d bytes", maxZipEntryBytes)}
		}
		opened, err := entry.Open()
		if err != nil {
			return nil, &Error{Phase: "xlsx", Cause: sanitize(err.Error())}
		}
		content, readErr := io.ReadAll(io.LimitReader(opened, maxZipEntryBytes+1))
		closeErr := opened.Close()
		if readErr != nil {
			return nil, &Error{Phase: "xlsx", Cause: sanitize(readErr.Error())}
		}
		if closeErr != nil {
			return nil, &Error{Phase: "xlsx", Cause: sanitize(closeErr.Error())}
		}
		if int64(len(content)) > maxZipEntryBytes {
			return nil, &Error{Phase: "xlsx", Cause: fmt.Sprintf("workbook entry exceeds %d bytes", maxZipEntryBytes)}
		}
		return content, nil
	}
	return nil, errMissingEntry
}

func parseWorkbookSheets(data []byte) ([]sheetRef, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var sheets []sheetRef
	for {
		token, tokenErr := decoder.Token()
		if tokenErr != nil {
			if tokenErr == io.EOF {
				return sheets, nil
			}
			return nil, &Error{Phase: "xlsx", Cause: sanitize(tokenErr.Error())}
		}
		element, ok := token.(xml.StartElement)
		if !ok || element.Name.Local != "sheet" {
			continue
		}
		nameValue := ""
		relationshipID := ""
		for _, attr := range element.Attr {
			if attr.Name.Local == "name" && attr.Name.Space == "" {
				nameValue = attr.Value
			}
			if attr.Name.Local == "id" && (strings.Contains(attr.Name.Space, "relationships") || attr.Name.Space == "r") {
				relationshipID = attr.Value
			}
		}
		if nameValue != "" && relationshipID != "" {
			sheets = append(sheets, sheetRef{Name: nameValue, RelationshipID: relationshipID})
		}
	}
}

func parseWorkbookRelationships(data []byte) (map[string]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	targets := map[string]string{}
	for {
		token, tokenErr := decoder.Token()
		if tokenErr != nil {
			if tokenErr == io.EOF {
				return targets, nil
			}
			return nil, &Error{Phase: "xlsx", Cause: sanitize(tokenErr.Error())}
		}
		element, ok := token.(xml.StartElement)
		if !ok || element.Name.Local != "Relationship" {
			continue
		}
		id := ""
		target := ""
		external := false
		for _, attr := range element.Attr {
			switch attr.Name.Local {
			case "Id":
				id = attr.Value
			case "Target":
				target = attr.Value
			case "TargetMode":
				external = attr.Value == "External"
			}
		}
		if id != "" && target != "" && !external {
			targets[id] = target
		}
	}
}

func resolveSheetPath(target string) string {
	trimmed := strings.TrimPrefix(target, "/")
	if strings.HasPrefix(trimmed, "xl/") {
		return trimmed
	}
	return "xl/" + trimmed
}

func parseSharedStrings(data []byte) ([]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var items []string
	var current strings.Builder
	inItem := false
	inText := false
	for {
		token, tokenErr := decoder.Token()
		if tokenErr != nil {
			if tokenErr == io.EOF {
				return items, nil
			}
			return nil, &Error{Phase: "xlsx", Cause: sanitize(tokenErr.Error())}
		}
		switch element := token.(type) {
		case xml.StartElement:
			if element.Name.Local == "si" {
				inItem = true
				current.Reset()
			}
			if inItem && element.Name.Local == "t" {
				inText = true
			}
		case xml.CharData:
			if inText {
				current.Write(element)
			}
		case xml.EndElement:
			if element.Name.Local == "t" {
				inText = false
			}
			if element.Name.Local == "si" {
				inItem = false
				items = append(items, current.String())
			}
		}
	}
}

func parseSheetCells(data []byte, shared []string) ([]sheetCell, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var cells []sheetCell
	var value strings.Builder
	cellType := ""
	currentCol, currentRow := 0, 0
	rowNumber := 0
	inValue := false
	inInlineText := false
	for {
		token, tokenErr := decoder.Token()
		if tokenErr == io.EOF {
			break
		}
		if tokenErr != nil {
			return nil, &Error{Phase: "xlsx", Cause: sanitize(tokenErr.Error())}
		}
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "row":
				rowNumber = 0
				for _, attr := range element.Attr {
					if attr.Name.Local == "r" {
						if parsed, convErr := strconv.Atoi(attr.Value); convErr == nil {
							rowNumber = parsed
						}
					}
				}
			case "c":
				cellType = ""
				currentCol, currentRow = 0, 0
				value.Reset()
				for _, attr := range element.Attr {
					switch attr.Name.Local {
					case "r":
						if col, row, ok := parseCellRef(attr.Value); ok {
							currentCol, currentRow = col, row
						}
					case "t":
						cellType = attr.Value
					}
				}
			case "v":
				inValue = true
				value.Reset()
			case "is":
				value.Reset()
				inInlineText = true
			}
		case xml.CharData:
			if inValue || inInlineText {
				value.Write(element)
			}
		case xml.EndElement:
			switch element.Name.Local {
			case "v":
				inValue = false
			case "c":
				inInlineText = false
				textValue := value.String()
				if cellType == "s" {
					index, convErr := strconv.Atoi(strings.TrimSpace(textValue))
					if convErr != nil || index < 0 || index >= len(shared) {
						return nil, &Error{Phase: "xlsx", Cause: "shared string index out of range"}
					}
					textValue = shared[index]
				}
				if currentRow == 0 {
					currentRow = rowNumber
				}
				if currentCol > 0 && currentRow > 0 && textValue != "" {
					cells = append(cells, sheetCell{Col: currentCol, Row: currentRow, Value: textValue})
				}
				cellType = ""
				value.Reset()
			}
		}
	}
	sort.Slice(cells, func(left, right int) bool {
		if cells[left].Row != cells[right].Row {
			return cells[left].Row < cells[right].Row
		}
		return cells[left].Col < cells[right].Col
	})
	return cells, nil
}

func usedCellBounds(cells []sheetCell) (int, int, int, int) {
	lowCol, lowRow := cells[0].Col, cells[0].Row
	highCol, highRow := lowCol, lowRow
	for _, cell := range cells[1:] {
		if cell.Col < lowCol {
			lowCol = cell.Col
		}
		if cell.Row < lowRow {
			lowRow = cell.Row
		}
		if cell.Col > highCol {
			highCol = cell.Col
		}
		if cell.Row > highRow {
			highRow = cell.Row
		}
	}
	return lowCol, lowRow, highCol, highRow
}

func parseCellRef(ref string) (int, int, bool) {
	index := 0
	for index < len(ref) && ref[index] >= 'A' && ref[index] <= 'Z' {
		index++
	}
	if index == 0 || index == len(ref) {
		return 0, 0, false
	}
	if index > 3 {
		return 0, 0, false
	}
	col := 0
	for position := 0; position < index; position++ {
		col = col*26 + int(ref[position]-'A') + 1
	}
	row, err := strconv.Atoi(ref[index:])
	if err != nil || row <= 0 {
		return 0, 0, false
	}
	if col > maxSheetColumns || row > maxSheetRows {
		return 0, 0, false
	}
	return col, row, true
}

func columnName(col int) string {
	letters := ""
	for col > 0 {
		remainder := (col - 1) % 26
		letters = string(rune('A'+remainder)) + letters
		col = (col - 1) / 26
	}
	return letters
}

func parseCellRange(text string) (int, int, int, int, error) {
	parts := strings.SplitN(text, ":", 2)
	startCol, startRow, ok := parseCellRef(strings.TrimSpace(parts[0]))
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("invalid cell reference %q", parts[0])
	}
	endCol, endRow := startCol, startRow
	if len(parts) == 2 {
		parsedCol, parsedRow, parsedOK := parseCellRef(strings.TrimSpace(parts[1]))
		if !parsedOK {
			return 0, 0, 0, 0, fmt.Errorf("invalid cell reference %q", parts[1])
		}
		endCol, endRow = parsedCol, parsedRow
	}
	if startCol > endCol || startRow > endRow {
		return 0, 0, 0, 0, fmt.Errorf("range start exceeds range end")
	}
	return startCol, startRow, endCol, endRow, nil
}
