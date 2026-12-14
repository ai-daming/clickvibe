package intakemedia

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

const (
	KindImage    = "image"
	KindAudio    = "audio"
	KindVideo    = "video"
	KindPDF      = "pdf"
	KindDOCX     = "docx"
	KindXLSX     = "xlsx"
	KindCSV      = "csv"
	KindText     = "text"
	KindMarkdown = "markdown"
	KindHTML     = "html"
)

const (
	maxInputBytes     = 64 << 20
	maxDecodePixels   = 25_000_000
	maxCommandStdout  = 16 << 20
	maxTextBytes      = 1 << 20
	maxPDFTextBytes   = 4 << 20
	maxSegmentOutput  = 4 << 20
	maxZipEntryBytes  = 32 << 20
	maxCellCount      = 20000
	maxSheetColumns   = 16384
	maxSheetRows      = 1048576
	maxLines          = 200_000
	maxCSVRows        = 200_000
	maxPDFPages       = 10000
	maxQueryChars     = 512
	maxQueryIndex     = 1_000_000_000
	maxCauseRunes     = 240
	defaultReadBudget = 60 * time.Second
)

const (
	mimePNG  = "image/png"
	mimeJPEG = "image/jpeg"
	mimeGIF  = "image/gif"
	mimePDF  = "application/pdf"
	mimeDOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	mimeXLSX = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	mimeCSV  = "text/csv"
	mimeText = "text/plain; charset=utf-8"
	mimeMD   = "text/markdown; charset=utf-8"
	mimeHTML = "text/html; charset=utf-8"
)

type Region struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type Query struct {
	Name        string  `json:"name,omitempty"`
	ContentType string  `json:"content_type,omitempty"`
	Sheet       string  `json:"sheet,omitempty"`
	Range       string  `json:"range,omitempty"`
	Page        int     `json:"page,omitempty"`
	EndPage     int     `json:"end_page,omitempty"`
	StartLine   int     `json:"start_line,omitempty"`
	EndLine     int     `json:"end_line,omitempty"`
	StartMS     int64   `json:"start_ms,omitempty"`
	EndMS       int64   `json:"end_ms,omitempty"`
	Region      *Region `json:"region,omitempty"`
	Transcribe  bool    `json:"transcribe,omitempty"`
}

type Segment struct {
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Text    string `json:"text"`
	Unclear bool   `json:"unclear,omitempty"`
}

type Result struct {
	Kind     string    `json:"kind"`
	Locator  string    `json:"locator"`
	Text     string    `json:"text,omitempty"`
	MIME     string    `json:"mime,omitempty"`
	Data     []byte    `json:"data,omitempty"`
	Segments []Segment `json:"segments,omitempty"`
	Partial  bool      `json:"partial,omitempty"`
	Unread   []string  `json:"unread,omitempty"`
}

type Options struct {
	TranscribeCommand []string      `json:"transcribe_command,omitempty"`
	Timeout           time.Duration `json:"timeout,omitempty"`
}

type Error struct {
	Phase string `json:"phase"`
	Cause string `json:"cause"`
}

func (err *Error) Error() string {
	return "intakemedia " + err.Phase + ": " + err.Cause
}

func Read(ctx context.Context, path string, query Query, opts Options) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, &Error{Phase: "prepare", Cause: "context canceled before read"}
	}
	if err := validateQuery(query); err != nil {
		return Result{}, err
	}
	budget := opts.Timeout
	if budget <= 0 {
		budget = defaultReadBudget
	}
	runCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	info, statErr := os.Stat(path)
	if statErr != nil {
		return Result{}, &Error{Phase: "open", Cause: sanitize(statErr.Error(), path)}
	}
	if !info.Mode().IsRegular() {
		return Result{}, &Error{Phase: "open", Cause: "path is not a regular file"}
	}
	if info.Size() > maxInputBytes {
		return Result{}, &Error{Phase: "open", Cause: fmt.Sprintf("file exceeds %d bytes", maxInputBytes)}
	}
	opened, openErr := os.Open(path)
	if openErr != nil {
		return Result{}, &Error{Phase: "open", Cause: sanitize(openErr.Error(), path)}
	}
	data, readErr := io.ReadAll(io.LimitReader(opened, maxInputBytes+1))
	closeErr := opened.Close()
	if readErr != nil {
		return Result{}, &Error{Phase: "open", Cause: sanitize(readErr.Error(), path)}
	}
	if closeErr != nil {
		return Result{}, &Error{Phase: "open", Cause: sanitize(closeErr.Error(), path)}
	}
	if int64(len(data)) > maxInputBytes {
		return Result{}, &Error{Phase: "open", Cause: fmt.Sprintf("file exceeds %d bytes", maxInputBytes)}
	}
	kind, mime, detectErr := detectKind(data, path, query)
	if detectErr != nil {
		return Result{}, detectErr
	}
	if err := validateQueryForKind(kind, query); err != nil {
		return Result{}, err
	}
	name := query.Name
	if name == "" {
		name = filepath.Base(path)
	}
	switch kind {
	case KindImage:
		return readImage(data, mime, query, name)
	case KindAudio:
		return readAudio(runCtx, path, mime, query, opts, name)
	case KindVideo:
		return readVideo(runCtx, path, mime, query, opts, name)
	case KindPDF:
		return readPDF(runCtx, path, query, name)
	case KindDOCX:
		return readDOCX(data, query, name)
	case KindXLSX:
		return readXLSX(data, query, name)
	case KindCSV:
		return readCSV(data, query, name)
	case KindHTML:
		return readHTML(data, query, name)
	default:
		return readLines(data, kind, mime, query, name)
	}
}

func detectKind(data []byte, path string, query Query) (string, string, error) {
	if len(data) == 0 {
		return "", "", &Error{Phase: "detect", Cause: "empty file"}
	}
	head := data
	if len(head) > 8192 {
		head = head[:8192]
	}
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return KindImage, mimePNG, nil
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return KindImage, mimeJPEG, nil
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return KindImage, mimeGIF, nil
	case bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("%PDF-")):
		return KindPDF, mimePDF, nil
	case bytes.HasPrefix(data, []byte("PK\x03\x04")), bytes.HasPrefix(data, []byte("PK\x05\x06")), bytes.HasPrefix(data, []byte("PK\x07\x08")):
		return detectZipKind(data)
	case len(data) > 12 && bytes.Equal(data[4:8], []byte("ftyp")):
		brand := string(data[8:12])
		if strings.HasPrefix(brand, "M4A") || strings.HasPrefix(brand, "M4B") || strings.HasPrefix(brand, "M4P") {
			return KindAudio, "audio/mp4", nil
		}
		if strings.HasPrefix(brand, "qt") {
			return KindVideo, "video/quicktime", nil
		}
		return KindVideo, "video/mp4", nil
	case bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		return KindVideo, "video/webm", nil
	case bytes.HasPrefix(data, []byte("RIFF")) && len(data) > 12 && bytes.Equal(data[8:12], []byte("WAVE")):
		return KindAudio, "audio/wav", nil
	case bytes.HasPrefix(data, []byte("fLaC")):
		return KindAudio, "audio/flac", nil
	case bytes.HasPrefix(data, []byte("OggS")):
		return KindAudio, "audio/ogg", nil
	case bytes.HasPrefix(data, []byte("ID3")), len(data) > 2 && looksLikeMP3Frame(data[0], data[1]):
		return KindAudio, "audio/mpeg", nil
	}
	if bytes.IndexByte(data, 0x00) >= 0 {
		return "", "", &Error{Phase: "detect", Cause: "unknown binary format"}
	}
	if !utf8.Valid(data) {
		return "", "", &Error{Phase: "detect", Cause: "text is not valid UTF-8"}
	}
	hintName := query.Name
	if hintName == "" {
		hintName = filepath.Base(path)
	}
	contentType := strings.ToLower(query.ContentType)
	switch {
	case strings.Contains(contentType, "html"):
		return KindHTML, mimeHTML, nil
	case strings.Contains(contentType, "markdown"):
		return KindMarkdown, mimeMD, nil
	}
	switch strings.ToLower(filepath.Ext(hintName)) {
	case ".md", ".markdown", ".mdown", ".mkd":
		return KindMarkdown, mimeMD, nil
	case ".html", ".htm":
		return KindHTML, mimeHTML, nil
	}
	lower := strings.ToLower(string(head))
	if strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html") {
		return KindHTML, mimeHTML, nil
	}
	if strings.ToLower(filepath.Ext(hintName)) == ".csv" || strings.Contains(strings.ToLower(query.ContentType), "csv") {
		return KindCSV, mimeCSV, nil
	}
	return KindText, mimeText, nil
}

func looksLikeMP3Frame(first byte, second byte) bool {
	if first != 0xff || second&0xe0 != 0xe0 {
		return false
	}
	if (second>>3)&0x03 == 0x01 {
		return false
	}
	if (second>>1)&0x03 == 0x00 {
		return false
	}
	return second>>4 != 0x0f
}

func detectZipKind(data []byte) (string, string, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", "", &Error{Phase: "detect", Cause: sanitize(err.Error())}
	}
	hasDocument := false
	hasWorkbook := false
	for _, entry := range reader.File {
		switch entry.Name {
		case "word/document.xml":
			hasDocument = true
		case "xl/workbook.xml":
			hasWorkbook = true
		}
		if hasDocument && hasWorkbook {
			break
		}
	}
	if hasDocument {
		return KindDOCX, mimeDOCX, nil
	}
	if hasWorkbook {
		return KindXLSX, mimeXLSX, nil
	}
	return "", "", &Error{Phase: "detect", Cause: "zip archive is neither docx nor xlsx"}
}

func validateQuery(query Query) error {
	if query.Page < 0 || query.EndPage < 0 {
		return &Error{Phase: "query", Cause: "page numbers must not be negative"}
	}
	if query.Page > 0 && query.EndPage > 0 && query.EndPage < query.Page {
		return &Error{Phase: "query", Cause: "end page precedes start page"}
	}
	if query.StartLine < 0 || query.EndLine < 0 {
		return &Error{Phase: "query", Cause: "line numbers must not be negative"}
	}
	if query.StartLine > 0 && query.EndLine > 0 && query.EndLine < query.StartLine {
		return &Error{Phase: "query", Cause: "end line precedes start line"}
	}
	if query.StartMS < 0 || query.EndMS < 0 {
		return &Error{Phase: "query", Cause: "millisecond values must not be negative"}
	}
	if query.StartMS > 0 && query.EndMS > 0 && query.EndMS < query.StartMS {
		return &Error{Phase: "query", Cause: "end milliseconds precede start milliseconds"}
	}
	if query.Page > maxQueryIndex || query.EndPage > maxQueryIndex || query.StartLine > maxQueryIndex || query.EndLine > maxQueryIndex {
		return &Error{Phase: "query", Cause: "page or line index exceeds the supported range"}
	}
	if query.StartMS > 1_000_000_000_000 || query.EndMS > 1_000_000_000_000 {
		return &Error{Phase: "query", Cause: "millisecond index exceeds the supported range"}
	}
	for _, longField := range []string{query.Name, query.ContentType, query.Sheet, query.Range} {
		if len([]rune(longField)) > maxQueryChars {
			return &Error{Phase: "query", Cause: "query field exceeds the supported length"}
		}
	}
	if query.Region != nil {
		region := query.Region
		if region.X < 0 || region.Y < 0 || region.Width <= 0 || region.Height <= 0 || region.X > maxDecodePixels || region.Y > maxDecodePixels || region.Width > maxDecodePixels || region.Height > maxDecodePixels {
			return &Error{Phase: "query", Cause: "region must have a positive size within image bounds"}
		}
	}
	return nil
}

func validateQueryForKind(kind string, query Query) error {
	reject := func(present bool, message string) error {
		if present {
			return &Error{Phase: "query", Cause: message}
		}
		return nil
	}
	pages := query.Page > 0 || query.EndPage > 0
	lines := query.StartLine > 0 || query.EndLine > 0
	times := query.StartMS > 0 || query.EndMS > 0 || query.Transcribe
	switch kind {
	case KindImage:
		return reject(pages || query.Sheet != "" || query.Range != "" || lines || times, fmt.Sprintf("page, line, time or transcription fields are not supported for %s files", kind))
	case KindPDF:
		return reject(query.Sheet != "" || query.Range != "" || lines || times || query.Region != nil, fmt.Sprintf("sheet, range, line, time, region or transcription fields are not supported for %s files", kind))
	case KindXLSX:
		return reject(pages || lines || times || query.Region != nil, fmt.Sprintf("page, line, time, region or transcription fields are not supported for %s files", kind))
	case KindCSV:
		return reject(pages || query.Sheet != "" || lines || times || query.Region != nil, fmt.Sprintf("page, sheet, line, time, region or transcription fields are not supported for %s files", kind))
	case KindText, KindMarkdown, KindHTML:
		return reject(pages || query.Sheet != "" || query.Range != "" || times || query.Region != nil, fmt.Sprintf("page, sheet, range, time, region or transcription fields are not supported for %s files", kind))
	case KindDOCX:
		return reject(pages || query.Sheet != "" || query.Range != "" || times || query.Region != nil, fmt.Sprintf("page, sheet, range, time, region or transcription fields are not supported for %s files", kind))
	case KindAudio, KindVideo:
		return reject(pages || query.Sheet != "" || query.Range != "" || lines || query.Region != nil, fmt.Sprintf("page, sheet, range, line or region fields are not supported for %s files", kind))
	}
	return nil
}

func sanitize(message string, secrets ...string) string {
	result := message
	for _, secret := range secrets {
		if secret != "" {
			result = strings.ReplaceAll(result, secret, "(file)")
		}
	}
	result = strings.Map(func(symbol rune) rune {
		if symbol == '\n' || symbol == '\r' || symbol == '\t' {
			return ' '
		}
		return symbol
	}, result)
	for strings.Contains(result, "  ") {
		result = strings.ReplaceAll(result, "  ", " ")
	}
	result = strings.TrimSpace(result)
	runes := []rune(result)
	if len(runes) > maxCauseRunes {
		result = string(runes[:maxCauseRunes]) + "..."
	}
	return result
}

type boundedWriter struct {
	buffer   bytes.Buffer
	limit    int64
	overflow bool
	cancel   context.CancelFunc
}

func (writer *boundedWriter) Write(chunk []byte) (int, error) {
	if writer.overflow {
		writer.cancel()
		return len(chunk), nil
	}
	room := writer.limit - int64(writer.buffer.Len())
	if int64(len(chunk)) > room {
		writer.buffer.Write(chunk[:max(room, 0)])
		writer.overflow = true
		writer.cancel()
		return len(chunk), nil
	}
	writer.buffer.Write(chunk)
	return len(chunk), nil
}

func runTool(ctx context.Context, phase string, label string, argv []string, stdoutLimit int64, secrets ...string) ([]byte, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	sysproc.SetProcessGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return sysproc.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	stdoutWriter := &boundedWriter{limit: stdoutLimit, cancel: cancel}
	cmd.Stdout = stdoutWriter
	if startErr := cmd.Start(); startErr != nil {
		return nil, &Error{Phase: phase, Cause: toolCause(label, argv[0], startErr, runCtx, secrets...)}
	}
	waitErr := cmd.Wait()
	if stdoutWriter.overflow {
		return nil, &Error{Phase: phase, Cause: fmt.Sprintf("%s output exceeded %d bytes", label, stdoutLimit)}
	}
	if waitErr != nil {
		return nil, &Error{Phase: phase, Cause: toolCause(label, argv[0], waitErr, runCtx, secrets...)}
	}
	return stdoutWriter.buffer.Bytes(), nil
}

func toolCause(label string, program string, err error, runCtx context.Context, secrets ...string) string {
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("%s timed out (read budget exhausted)", label)
	case errors.Is(runCtx.Err(), context.Canceled):
		return fmt.Sprintf("%s canceled", label)
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Sprintf("%s not available", label)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Sprintf("%s exited with code %d", label, exitErr.ExitCode())
	}
	return sanitize(strings.ReplaceAll(err.Error(), program, label), secrets...)
}

func errorSummary(err error) string {
	var mediaErr *Error
	if errors.As(err, &mediaErr) {
		return mediaErr.Phase + ": " + mediaErr.Cause
	}
	return sanitize(err.Error())
}

func windowLines(lines []string, query Query, name string, kind string, mime string, locatorLabel string, unit string, phase string) (Result, error) {
	total := len(lines)
	start := query.StartLine
	if start == 0 {
		start = 1
	}
	if start > total {
		return Result{}, &Error{Phase: phase, Cause: fmt.Sprintf("%s start %d beyond %d available", unit, start, total)}
	}
	end := query.EndLine
	if end == 0 || end > total {
		end = total
	}
	if end < start {
		return Result{}, &Error{Phase: phase, Cause: fmt.Sprintf("%s window ends before it starts", unit)}
	}
	var text strings.Builder
	coveredEnd := start - 1
	unread := make([]string, 0, 3)
	truncated := false
	for index := start; index <= end; index++ {
		line := lines[index-1]
		prospective := text.Len() + len(line)
		if index > start {
			prospective++
		}
		if prospective > maxTextBytes {
			truncated = true
			break
		}
		if index > start {
			text.WriteString("\n")
		}
		text.WriteString(line)
		coveredEnd = index
	}
	if truncated {
		unread = append(unread, fmt.Sprintf("%s %d-%d exceed the output limit", unit, coveredEnd+1, end))
	}
	if start > 1 {
		unread = append(unread, fmt.Sprintf("%s 1-%d", unit, start-1))
	}
	if end < total {
		unread = append(unread, fmt.Sprintf("%s %d-%d", unit, end+1, total))
	}
	if truncated && coveredEnd < start {
		return Result{}, &Error{Phase: phase, Cause: fmt.Sprintf("first %s exceeds the %d byte output limit", unit, maxTextBytes)}
	}
	return Result{
		Kind:    kind,
		MIME:    mime,
		Text:    text.String(),
		Locator: fmt.Sprintf("%s#%s%d-%d", name, locatorLabel, start, coveredEnd),
		Unread:  unread,
		Partial: len(unread) > 0,
	}, nil
}

func segmentSpan(segments []Segment) (int64, int64) {
	startValue := segments[0].StartMS
	endValue := segments[0].EndMS
	for _, segment := range segments[1:] {
		if segment.StartMS < startValue {
			startValue = segment.StartMS
		}
		if segment.EndMS > endValue {
			endValue = segment.EndMS
		}
	}
	return startValue, endValue
}
