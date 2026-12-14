package intakemedia

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"html"
	"io"
	"strings"
)

func readCSV(data []byte, query Query, name string) (Result, error) {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = -1
	startRow, endRow := 1, 0
	startCol, endCol := 0, 0
	rangeUsed := false
	if query.Range != "" {
		rangeLowCol, rangeLowRow, rangeHighCol, rangeHighRow, rangeErr := parseCellRange(query.Range)
		if rangeErr != nil {
			return Result{}, &Error{Phase: "query", Cause: sanitize(rangeErr.Error())}
		}
		rangeUsed = true
		startCol, startRow, endCol, endRow = rangeLowCol, rangeLowRow, rangeHighCol, rangeHighRow
	} else {
		if query.StartLine > 0 {
			startRow = query.StartLine
		}
		if query.EndLine > 0 {
			endRow = query.EndLine
		}
	}
	maxCols := 0
	if rangeUsed {
		scanReader := csv.NewReader(bytes.NewReader(data))
		scanReader.FieldsPerRecord = -1
		for scanned := 0; scanned < maxCSVRows; scanned++ {
			record, scanErr := scanReader.Read()
			if scanErr == io.EOF {
				break
			}
			if scanErr != nil {
				return Result{}, &Error{Phase: "csv", Cause: sanitize(scanErr.Error())}
			}
			if len(record) > maxCols {
				maxCols = len(record)
			}
		}
		if startCol > maxCols {
			return Result{}, &Error{Phase: "csv", Cause: fmt.Sprintf("range starts at column %s beyond the available columns (%d)", columnName(startCol), maxCols)}
		}
	}
	var text strings.Builder
	unread := make([]string, 0, 3)
	if rangeUsed && endCol > maxCols {
		unread = append(unread, fmt.Sprintf("columns beyond %s clipped to the available columns", columnName(maxCols)))
		endCol = maxCols
	}
	totalRows := 0
	coveredEnd := startRow - 1
	textTruncated := false
	rowLimitHit := false
	for {
		record, readErr := reader.Read()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return Result{}, &Error{Phase: "csv", Cause: sanitize(readErr.Error())}
		}
		totalRows++
		if len(record) > maxCols {
			maxCols = len(record)
		}
		if totalRows > maxCSVRows {
			rowLimitHit = true
			break
		}
		if totalRows < startRow {
			continue
		}
		if endRow > 0 && totalRows > endRow {
			continue
		}
		line := ""
		if rangeUsed {
			picked := make([]string, 0, endCol-startCol+1)
			for col := startCol; col <= endCol; col++ {
				if col <= len(record) {
					picked = append(picked, record[col-1])
				} else {
					picked = append(picked, "")
				}
			}
			line = strings.Join(picked, "\t")
		} else {
			line = strings.Join(record, "\t")
		}
		prospective := text.Len() + len(line)
		prospective++
		if prospective > maxTextBytes {
			textTruncated = true
			break
		}
		if coveredEnd >= startRow {
			text.WriteString("\n")
		}
		text.WriteString(line)
		coveredEnd = totalRows
	}
	if totalRows == 0 {
		return Result{}, &Error{Phase: "csv", Cause: "no rows"}
	}
	if coveredEnd < startRow {
		return Result{}, &Error{Phase: "csv", Cause: fmt.Sprintf("no rows in rows %d-%d", startRow, endRow)}
	}
	if textTruncated {
		unread = append(unread, fmt.Sprintf("rows %d and later exceed the output limit", coveredEnd+1))
	}
	if rowLimitHit {
		unread = append(unread, fmt.Sprintf("rows %d and later exceed the row count limit", maxCSVRows+1))
	}
	if startRow > 1 {
		unread = append(unread, fmt.Sprintf("rows 1-%d", startRow-1))
	}
	if endRow == 0 {
		endRow = totalRows
	}
	if endRow < totalRows && coveredEnd < totalRows {
		unread = append(unread, fmt.Sprintf("rows %d-%d", coveredEnd+1, totalRows))
	}
	if rangeUsed && startCol > 1 {
		unread = append(unread, fmt.Sprintf("columns %s-%s in rows %d-%d are not included", columnName(1), columnName(startCol-1), startRow, coveredEnd))
	}
	if rangeUsed && maxCols > endCol {
		unread = append(unread, fmt.Sprintf("columns %s-%s in rows %d-%d are not included", columnName(endCol+1), columnName(maxCols), startRow, coveredEnd))
	}
	locator := fmt.Sprintf("%s#rows=%d-%d", name, startRow, coveredEnd)
	if rangeUsed {
		locator = fmt.Sprintf("%s#%s%d:%s%d", name, columnName(startCol), startRow, columnName(endCol), coveredEnd)
	}
	return Result{
		Kind:    KindCSV,
		MIME:    mimeCSV,
		Text:    text.String(),
		Locator: locator,
		Unread:  unread,
		Partial: len(unread) > 0,
	}, nil
}

func readLines(data []byte, kind string, mime string, query Query, name string) (Result, error) {
	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := make([]string, 0, 1024)
	rest := normalized
	lineLimitHit := false
	for len(lines) < maxLines {
		newline := strings.IndexByte(rest, '\n')
		if newline < 0 {
			lines = append(lines, rest)
			rest = ""
			break
		}
		lines = append(lines, rest[:newline])
		rest = rest[newline+1:]
	}
	if rest != "" {
		lineLimitHit = true
	}
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return Result{}, &Error{Phase: "text", Cause: "file has no readable content"}
	}
	if len(lines) == 1 && lines[0] == "" {
		return Result{}, &Error{Phase: "text", Cause: "file has no readable content"}
	}
	result, err := windowLines(lines, query, name, kind, mime, "L", "lines", "text")
	if err != nil {
		return Result{}, err
	}
	if lineLimitHit {
		result.Unread = append(result.Unread, fmt.Sprintf("lines beyond %d were not counted (line limit)", maxLines))
		result.Partial = true
	}
	return result, nil
}

func readHTML(data []byte, query Query, name string) (Result, error) {
	lines, lineLimitHit := htmlVisibleLines(data)
	if len(lines) == 0 {
		return Result{}, &Error{Phase: "html", Cause: "no visible text found"}
	}
	result, err := windowLines(lines, query, name, KindHTML, mimeHTML, "L", "lines", "html")
	if err != nil {
		return Result{}, err
	}
	if lineLimitHit {
		result.Unread = append(result.Unread, fmt.Sprintf("lines beyond %d were not counted (line limit)", maxLines))
		result.Partial = true
	}
	return result, nil
}

var htmlSkipTags = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"template": true,
	"head":     true,
	"title":    true,
	"svg":      true,
	"iframe":   true,
}

var htmlBlockTags = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "td": true, "th": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"table": true, "ul": true, "ol": true, "section": true, "article": true,
	"header": true, "footer": true, "main": true, "blockquote": true, "pre": true,
	"hr": true, "dl": true, "dt": true, "dd": true, "figure": true, "figcaption": true,
}

func tagHidesContent(rawTag string) bool {
	if strings.Contains(rawTag, " hidden") {
		return true
	}
	return strings.Contains(rawTag, "display:none") || strings.Contains(rawTag, "display: none") ||
		strings.Contains(rawTag, "visibility:hidden") || strings.Contains(rawTag, "visibility: hidden")
}

func htmlVisibleLines(data []byte) ([]string, bool) {
	var output strings.Builder
	position := 0
	skipTag := ""
	lineLimitHit := false
	for position < len(data) {
		open := bytes.IndexByte(data[position:], '<')
		if open < 0 {
			if skipTag == "" {
				output.Write(data[position:])
			}
			break
		}
		if skipTag == "" {
			output.Write(data[position : position+open])
		}
		position += open
		if bytes.HasPrefix(data[position:], []byte("<!--")) {
			end := bytes.Index(data[position:], []byte("-->"))
			if end < 0 {
				position = len(data)
			} else {
				position += end + 3
			}
			continue
		}
		quote := byte(0)
		offset := position + 1
		closeIndex := -1
		for offset < len(data) {
			current := data[offset]
			if quote != 0 {
				if current == quote {
					quote = 0
				}
			} else if current == '"' || current == '\'' {
				quote = current
			} else if current == '<' {
				closeIndex = -2
				break
			} else if current == '>' {
				closeIndex = offset
				break
			}
			offset++
		}
		if closeIndex == -2 {
			if skipTag == "" {
				output.WriteByte('<')
			}
			position++
			continue
		}
		if closeIndex < 0 {
			if skipTag == "" {
				output.Write(data[position:])
			}
			break
		}
		tag := strings.ToLower(string(data[position+1 : closeIndex]))
		position = closeIndex + 1
		if strings.HasPrefix(tag, "/") {
			name := strings.TrimSpace(strings.TrimPrefix(tag, "/"))
			if skipTag != "" && name == skipTag {
				skipTag = ""
			} else if skipTag == "" && htmlBlockTags[name] {
				output.WriteString("\n")
			}
			continue
		}
		name := tag
		if spaceIndex := strings.IndexAny(name, " \t\n\r"); spaceIndex >= 0 {
			name = name[:spaceIndex]
		}
		name = strings.TrimSuffix(name, "/")
		if skipTag != "" {
			continue
		}
		if htmlSkipTags[name] || tagHidesContent(tag) {
			skipTag = name
			continue
		}
		if name == "br" || htmlBlockTags[name] {
			output.WriteString("\n")
		}
	}
	visible := html.UnescapeString(output.String())
	var lines []string
	for raw := range strings.SplitSeq(visible, "\n") {
		if len(lines) >= maxLines {
			lineLimitHit = true
			break
		}
		line := strings.Join(strings.Fields(raw), " ")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, lineLimitHit
}
