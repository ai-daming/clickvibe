package node

// Validation and content scanning for sealed temporary Team diagnostics
// (#640): shape/ownership/provenance, end-to-end gzip verification, and
// NDJSON key-failure-fact detection used by the preview and sweep.

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// validateTeamDiagnostics verifies one sealed diagnostics directory holds
// only recognized managed diagnostics files. deep additionally reads every
// compressed history end to end (header provenance + CRC) before deletion;
// the preview keeps the cheap shape check.
func validateTeamDiagnostics(dir string, deep bool) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, e := range entries {
		if !teamDiagFile(e.Name()) {
			return 0, errors.New("unrecognized entry")
		}
		path := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(path)
		if err != nil {
			return 0, err
		}
		if !fi.Mode().IsRegular() || !owned(fi) || !tempwrite.SameUser(fi) {
			return 0, errors.New("not a managed regular file")
		}
		if e.Name() != teamLogName {
			if !gzipOurs(path) {
				return 0, errors.New("archive lacks provenance")
			}
			if deep {
				if err := verifyTeamLogGzip(path); err != nil {
					return 0, err
				}
			}
		}
		total += fi.Size()
	}
	return total, nil
}

// scanTeamLogContent reports whether a diagnostics directory holds any key
// failure fact and whether its content can be verified at all. Every line
// must be one JSON record from the obs boundary; a WARN/ERROR level, a
// failed status or a non-empty err field is a key failure fact. Anything
// malformed or unclear is unverifiable and therefore kept, never assumed
// success-only. Duplicate and compressed histories are scanned too.
func scanTeamLogContent(dir string) (hasFailure, unverifiable bool, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, true, err
	}
	for _, e := range entries {
		if !teamDiagFile(e.Name()) {
			return false, true, errors.New("unrecognized entry")
		}
		path := filepath.Join(dir, e.Name())
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return false, true, err
		}
		fi, serr := f.Stat()
		if serr != nil || !fi.Mode().IsRegular() {
			f.Close()
			return false, true, errors.New("not a regular file")
		}
		var r io.Reader = f
		var zr *gzip.Reader
		if e.Name() != teamLogName {
			zr, err = gzip.NewReader(f)
			if err != nil {
				f.Close()
				return false, true, err
			}
			if zr.Header.Comment != gzipMark {
				zr.Close()
				f.Close()
				return false, true, errors.New("archive lacks provenance")
			}
			r = zr
		}
		fail, unknown, scanErr := scanTeamLogLines(r)
		if zr != nil {
			if cerr := zr.Close(); scanErr == nil {
				scanErr = cerr
			}
		}
		f.Close()
		if scanErr != nil {
			return hasFailure || fail, true, scanErr
		}
		if unknown {
			unverifiable = true
		}
		if fail {
			hasFailure = true
		}
	}
	return hasFailure, unverifiable, nil
}

// scanTeamLogLines parses one NDJSON diagnostics stream. A line over the
// bounded read is unverifiable rather than silently dropped.
func scanTeamLogLines(r io.Reader) (hasFailure, unverifiable bool, err error) {
	const maxLine = 1 << 20
	br := bufio.NewReaderSize(r, maxLine)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > maxLine {
			return hasFailure, true, nil
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var rec map[string]json.RawMessage
			if json.Unmarshal([]byte(trimmed), &rec) != nil {
				unverifiable = true
			} else {
				level := rawJSONString(rec["level"])
				switch level {
				case "INFO", "DEBUG":
				case "WARN", "ERROR":
					hasFailure = true
				default:
					unverifiable = true
				}
				if rawJSONString(rec["status"]) == "failed" {
					hasFailure = true
				}
				if raw := rec["err"]; len(raw) > 0 && string(raw) != "null" && rawJSONString(raw) != "" {
					hasFailure = true
				}
			}
		}
		if rerr == io.EOF {
			return hasFailure, unverifiable, nil
		}
		if rerr != nil {
			return hasFailure, true, rerr
		}
	}
}

func rawJSONString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// verifyTeamLogGzip reads one compressed history end to end, checking this
// program's provenance marker and the gzip CRC before the sweep deletes it.
func verifyTeamLogGzip(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return errors.New("archive is not a regular file")
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if zr.Header.Comment != gzipMark {
		zr.Close()
		return errors.New("archive lacks provenance")
	}
	if _, err := io.Copy(io.Discard, zr); err != nil {
		zr.Close()
		return err
	}
	return zr.Close()
}
