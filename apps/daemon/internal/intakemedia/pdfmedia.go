package intakemedia

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func readPDF(ctx context.Context, path string, query Query, name string) (Result, error) {
	totalPages := pdfPageCount(ctx, path)
	start := query.Page
	if start == 0 {
		start = 1
	}
	end := query.EndPage
	if end == 0 {
		if query.Page > 0 {
			end = start
		} else {
			end = totalPages
		}
	}
	if end > 0 && end < start {
		return Result{}, &Error{Phase: "query", Cause: "end page precedes start page"}
	}
	if end-start+1 > maxPDFPages {
		return Result{}, &Error{Phase: "query", Cause: fmt.Sprintf("page window exceeds %d pages", maxPDFPages)}
	}
	if totalPages > 0 && start > totalPages {
		return Result{}, &Error{Phase: "query", Cause: fmt.Sprintf("page %d beyond %d available", start, totalPages)}
	}
	if end == 0 && totalPages == 0 && query.EndPage == 0 {
		end = maxPDFPages
	}
	argv := []string{"pdftotext", "-enc", "UTF-8", "-f", strconv.Itoa(start)}
	if end > 0 {
		argv = append(argv, "-l", strconv.Itoa(end))
	}
	argv = append(argv, path, "-")
	stdout, err := runTool(ctx, "pdf-extract", "pdftotext", argv, maxPDFTextBytes, path)
	if err != nil {
		return Result{}, err
	}
	pages := strings.SplitN(string(stdout), "\f", maxPDFPages+1)
	if len(pages) > 1 && strings.TrimSpace(pages[len(pages)-1]) == "" {
		pages = pages[:len(pages)-1]
	}
	unknownTotal := totalPages == 0
	if len(pages) > maxPDFPages {
		pages = pages[:maxPDFPages]
	}
	if len(pages) == 0 {
		return Result{}, &Error{Phase: "pdf-extract", Cause: "pdftotext produced no page content"}
	}
	var text strings.Builder
	unread := make([]string, 0, 3)
	readableCount := 0
	for index, pageText := range pages {
		pageNumber := start + index
		trimmed := strings.TrimSpace(pageText)
		if trimmed == "" {
			unread = append(unread, fmt.Sprintf("page %d has no text", pageNumber))
			continue
		}
		readableCount++
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(fmt.Sprintf("[page %d]\n%s", pageNumber, trimmed))
	}
	if readableCount == 0 && start == end {
		return renderPDFPageFallback(ctx, path, start, totalPages, name)
	}
	if readableCount == 0 {
		return Result{}, &Error{Phase: "pdf-extract", Cause: fmt.Sprintf("no readable text on pages %d-%d", start, start+len(pages)-1)}
	}
	coveredEnd := start + len(pages) - 1
	if start > 1 {
		unread = append(unread, fmt.Sprintf("pages 1-%d", start-1))
	}
	if totalPages > 0 && coveredEnd < totalPages {
		unread = append(unread, fmt.Sprintf("pages %d-%d", coveredEnd+1, totalPages))
	}
	if unknownTotal {
		unread = append(unread, fmt.Sprintf("pages %d and later (total page count unavailable)", coveredEnd+1))
	}
	return Result{
		Kind:    KindPDF,
		MIME:    mimePDF,
		Text:    text.String(),
		Locator: fmt.Sprintf("%s#pages=%d-%d", name, start, coveredEnd),
		Unread:  unread,
		Partial: len(unread) > 0,
	}, nil
}

func renderPDFPageFallback(ctx context.Context, path string, pageNumber int, totalPages int, name string) (Result, error) {
	argv := []string{"pdftoppm", "-f", strconv.Itoa(pageNumber), "-l", strconv.Itoa(pageNumber), "-png", "-singlefile", "-scale-to", "2048", path}
	stdout, err := runTool(ctx, "pdf-render", "pdftoppm", argv, maxCommandStdout, path)
	if err != nil {
		return Result{}, err
	}
	frame, validateErr := validatedPNG(stdout, "pdf-render")
	if validateErr != nil {
		return Result{}, validateErr
	}
	unread := []string{fmt.Sprintf("page %d has no text layer; only a rendered image is provided", pageNumber)}
	if totalPages > 0 && pageNumber > 1 {
		unread = append(unread, fmt.Sprintf("pages 1-%d", pageNumber-1))
	}
	if totalPages > 0 && pageNumber < totalPages {
		unread = append(unread, fmt.Sprintf("pages %d-%d", pageNumber+1, totalPages))
	}
	if totalPages == 0 {
		unread = append(unread, "other pages could not be counted or were not read (total page count unavailable)")
	}
	return Result{
		Kind:    KindPDF,
		MIME:    mimePNG,
		Data:    frame,
		Locator: fmt.Sprintf("%s#page=%d", name, pageNumber),
		Partial: true,
		Unread:  unread,
	}, nil
}

func pdfPageCount(ctx context.Context, path string) int {
	argv := []string{"pdfinfo", path}
	stdout, err := runTool(ctx, "pdf-info", "pdfinfo", argv, 4096, path)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		if value, found := strings.CutPrefix(line, "Pages:"); found {
			pages, convErr := strconv.Atoi(strings.TrimSpace(value))
			if convErr == nil && pages > 0 {
				return pages
			}
		}
	}
	return 0
}
