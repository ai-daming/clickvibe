package intakemedia

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadXLSXMissingRelsReturnsPhaseError(test *testing.T) {
	directory := test.TempDir()
	entries := xlsxEntries(xlsxSheet1)
	delete(entries, "xl/_rels/workbook.xml.rels")
	full := writeFile(test, directory, "book.xlsx", buildZip(test, entries))
	_, err := Read(context.Background(), full, Query{}, Options{})
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || mediaErr.Phase != "xlsx" {
		test.Fatalf("err %v", err)
	}
	if strings.Contains(mediaErr.Cause, "rels") || strings.Contains(mediaErr.Cause, "/") {
		test.Fatalf("cause leaks entry path: %q", mediaErr.Cause)
	}
}

func TestReadXLSXMissingWorksheetReturnsPhaseError(test *testing.T) {
	directory := test.TempDir()
	entries := xlsxEntries(xlsxSheet1)
	delete(entries, "xl/worksheets/sheet1.xml")
	full := writeFile(test, directory, "book.xlsx", buildZip(test, entries))
	_, err := Read(context.Background(), full, Query{}, Options{})
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || mediaErr.Phase != "xlsx" {
		test.Fatalf("err %v", err)
	}
	if strings.Contains(mediaErr.Cause, ".xml") || strings.Contains(mediaErr.Cause, "/") {
		test.Fatalf("cause leaks entry path: %q", mediaErr.Cause)
	}
}

func TestReadAudioRejectsBlankTextSegment(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, `[{"start_ms":10,"end_ms":20,"text":"   "}]`)
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{filepath.Join(directory, "transcriber")}})
	expectPhase(test, err, "transcribe")
}

func TestReadAudioTranscribeFailureUsesFixedLabel(test *testing.T) {
	directory := test.TempDir()
	stubTool(test, directory, "sneaky tool", "exit 3\n")
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{filepath.Join(directory, "sneaky tool")}})
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || mediaErr.Phase != "transcribe" {
		test.Fatalf("err %v", err)
	}
	if !strings.Contains(mediaErr.Cause, "transcriber exited with code 3") {
		test.Fatalf("cause %q", mediaErr.Cause)
	}
	if strings.Contains(mediaErr.Cause, "sneaky tool") || strings.Contains(mediaErr.Cause, directory) {
		test.Fatalf("cause leaks command: %q", mediaErr.Cause)
	}
}

func TestDetectKindIgnoresEmbeddedPDFMarker(test *testing.T) {
	kind, _, err := detectKind([]byte("app log: saw %PDF- banner today"), "note.log", Query{})
	if err != nil {
		test.Fatalf("detect: %v", err)
	}
	if kind == KindPDF {
		test.Fatalf("embedded marker detected as PDF")
	}
	kind, _, err = detectKind([]byte("\n %PDF-1.4 rest"), "doc.pdf", Query{})
	if err != nil || kind != KindPDF {
		test.Fatalf("leading whitespace pdf kind=%s err=%v", kind, err)
	}
}
