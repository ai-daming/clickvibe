package responder

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Report reading bounds.
const (
	// maxReportFiles caps distinct report file references per Respond call.
	maxReportFiles = 3
	// maxReportFileBytes bounds the bytes read from ONE referenced report
	// file; anything larger retains the inline summary instead.
	maxReportFileBytes = 64 << 10
	// maxExcerptRunes bounds ONE report excerpt embedded into the model
	// prompt, so even a maximal whitelist read cannot blow the prompt size.
	maxExcerptRunes = maxReportRunes
	// maxExtractionRunes truncates the scoped extraction input BEFORE the
	// report-reference regex runs, so an adversarially large ReviewReport
	// can never turn extraction into an expensive scan.
	maxExtractionRunes = 8192
)

// reportRefRe extracts path-like report references (absolute or home
// relative) from the trusted Task ReviewReport metadata. Extraction is
// deliberately liberal; all containment and safety decisions happen at
// read time. Only ReviewReport data is ever passed through this: user
// text and model output never reach report extraction.
var reportRefRe = regexp.MustCompile(`(?:~/|/)[0-9A-Za-z._@+-]+(?:/[0-9A-Za-z._@+-]+)*`)

// reportExcerpt is one successfully read report file's redacted content.
type reportExcerpt struct {
	Ref  string
	Text string
}

// expandHome resolves a leading ~/ reference against the given home dir.
func expandHome(p, home string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home == "" {
			return p
		}
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

// extractReportRefs extracts distinct, home-expanded report file
// references from the trusted ReviewReport text, capped at maxReportFiles.
// The input is truncated to maxExtractionRunes before the regex runs.
func extractReportRefs(report, home string) []string {
	if strings.TrimSpace(report) == "" {
		return nil
	}
	report = boundRunes(report, maxExtractionRunes)
	seen := map[string]bool{}
	var refs []string
	for _, m := range reportRefRe.FindAllString(report, -1) {
		m = expandHome(strings.TrimRight(m, "."), home)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		refs = append(refs, m)
		if len(refs) >= maxReportFiles {
			break
		}
	}
	return refs
}

// readReportFile reads ONE referenced report file race-safely: the
// reference must resolve strictly inside a configured report directory,
// traversal and symlink escapes are rejected by os.Root, and only regular,
// bounded, valid-UTF-8, text-shaped files are accepted. On any failure
// (outside the whitelist, unreadable, oversized, binary) it returns false
// and the caller retains the inline summary; no content is forwarded.
func readReportFile(dirs []string, ref string, maxBytes int64) (string, bool) {
	if ref == "" || !filepath.IsAbs(ref) {
		return "", false
	}
	clean := filepath.Clean(ref)
	if clean == "." || clean == "/" || strings.ContainsRune(clean, 0) {
		return "", false
	}
	for _, dir := range dirs {
		rel, err := filepath.Rel(dir, clean)
		if err != nil || rel == ".." || rel == "." ||
			filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue // not contained in this root
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		text, ok := readRootFile(root, rel, maxBytes)
		_ = root.Close()
		if ok {
			return text, true
		}
	}
	return "", false
}

// readRootFile opens rel inside root NONBLOCKING and applies the regular-
// file, size and text-shape gates. Opening with O_NONBLOCK first is the
// race-safe equivalent of open-then-fstat on the SAME file descriptor: a
// FIFO (or symlink to one) would otherwise block forever inside root.Open
// before Stat could ever reveal its mode, while a path swapped between
// Stat and Open could pass a stale check. O_NONBLOCK makes the open of a
// FIFO return immediately on the deployment OS (linux/darwin, the same
// unix targets as the rest of the bridge), fstat then rejects the opened
// non-regular object, and os.Root containment applies to the open itself.
// Only regular, bounded, valid-UTF-8, text-shaped files are accepted. On
// any failure (outside the whitelist, unreadable, oversized, binary) it
// returns false and the caller retains the inline summary; no content is
// forwarded.
func readRootFile(root *os.Root, rel string, maxBytes int64) (string, bool) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return "", false
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", false // binary or invalid text: never forwarded
	}
	return redactForModel(string(data)), true
}

// collectReports extracts references ONLY from the trusted ReviewReport
// data and reads them contained. It returns the redacted excerpts and the
// sanitized references that could not be read (so the model is told
// plainly it has not seen them instead of inventing content).
func (r *Responder) collectReports(reviewReport string) ([]reportExcerpt, []string) {
	var excerpts []reportExcerpt
	var unreadable []string
	for _, ref := range extractReportRefs(reviewReport, r.home) {
		if text, ok := readReportFile(r.reportDirs, ref, maxReportFileBytes); ok {
			// Bound what actually reaches the model: the read bound is a
			// filesystem budget, the excerpt bound is the prompt budget.
			excerpts = append(excerpts, reportExcerpt{Ref: ref, Text: boundRunes(text, maxExcerptRunes)})
		} else {
			unreadable = append(unreadable, ref)
		}
	}
	return excerpts, unreadable
}

// redactForModel redacts configured forwarded credential values and
// common credential patterns from data that will be embedded into a model
// prompt, preserving line structure so report content stays readable.
func redactForModel(s string) string {
	return redactCredentials(s)
}
