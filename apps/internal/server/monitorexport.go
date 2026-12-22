package server

// Token Monitor compatible export (#645). The Server's own archives stay
// the single authoritative record; this sweep only materializes the
// already-harvested native session originals (Team journal files and
// Intake call attachments) into one stable, digest-named directory per
// CLI, so an external usage monitor (tokscale via Token Monitor's
// extraScanPaths / TOKSCALE_EXTRA_DIRS) can read them without a second
// copy of any consumption record. Everything here is additive and
// idempotent: a destination file is named by the content digest it was
// verified against, so a full rescan after the online source was
// compressed into the issue archive — or after a restart, a repeat sync
// or a killed sweep — neither doubles nor loses anything. Failures are
// bounded diagnostics plus an explicit gap; they never delete, and a
// missing original is a named gap, never a measured zero.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// monitorScanCLIs lists the CLIs whose native session layout the external
// scanner supports. Anything else is exported as a named gap, never
// guessed into another CLI's directory.
var monitorScanCLIs = map[string]bool{"pi": true, "codex": true, "claude": true}

// monitorExportRoot is the managed top-level directory, relative to the
// Server root, that external connection configuration points at.
const monitorExportRoot = "logs" + string(filepath.Separator) + "sessions"

// MonitorExportResult is one sweep's bounded outcome.
type MonitorExportResult struct {
	Exported int      // original session files materialized (first time)
	Skipped  int      // already present, digest-identical
	Gaps     []string // bounded, redacted gaps: missing originals, unsupported CLIs, read failures
}

// MaintainMonitorExport runs the Token Monitor export sweep on its own
// lifecycle: one round at startup and then hourly. Like every Server
// sweep it never blocks claims, deliveries or the archive.
func (s *Server) MaintainMonitorExport(ctx context.Context) {
	if err := s.sweepMonitorExport(); err != nil {
		fmt.Fprintln(os.Stderr, "monitor export:", Safe(err))
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.sweepMonitorExport(); err != nil {
				fmt.Fprintln(os.Stderr, "monitor export:", Safe(err))
			}
		}
	}
}

// sweepMonitorExport walks the journal events (online records and
// compressed issue archives alike) and the Intake call records, and
// materializes every referenced native session original it has not
// exported yet.
func (s *Server) sweepMonitorExport() error {
	res := &MonitorExportResult{}
	s.exportTeamJournalOriginals(res)
	s.exportIntakeNativeOriginals(res)
	for _, gap := range res.Gaps {
		fmt.Fprintln(os.Stderr, "monitor export gap:", gap)
	}
	return nil
}

// exportOriginal materializes one digest-verified native session file
// into the CLI's export directory. The destination name is the content
// digest plus the source's own extension, so the same bytes are written
// exactly once and any earlier copy of the same content is a skip, not a
// second write.
func (s *Server) exportOriginal(res *MonitorExportResult, cli, digest, rel string, read func() (io.ReadCloser, error)) {
	if !monitorScanCLIs[cli] {
		res.Gaps = append(res.Gaps, fmt.Sprintf("unsupported cli %q for native file %s", cli, rel))
		return
	}
	if !monitorNativeRel(rel) {
		res.Gaps = append(res.Gaps, fmt.Sprintf("native file reference %q is not a managed native path", rel))
		return
	}
	ext := strings.ToLower(filepath.Ext(rel))
	if ext != ".jsonl" && ext != ".json" {
		res.Gaps = append(res.Gaps, fmt.Sprintf("native file %s has an unsupported extension", rel))
		return
	}
	dir := filepath.Join(s.root, monitorExportRoot, cli)
	dest := filepath.Join(dir, digest+ext)
	if _, err := os.Lstat(dest); err == nil {
		res.Skipped++
		return
	} else if !errors.Is(err, fs.ErrNotExist) {
		res.Gaps = append(res.Gaps, fmt.Sprintf("%s: %v", monitorExportDiag(dest), err))
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		res.Gaps = append(res.Gaps, fmt.Sprintf("%s: %v", monitorExportDiag(dir), err))
		return
	}
	src, err := read()
	if err != nil {
		res.Gaps = append(res.Gaps, fmt.Sprintf("native file %s (%s): %v", rel, monitorExportDiag(digest), err))
		return
	}
	defer src.Close()
	tmp, err := os.CreateTemp(dir, ".monitor-*.tmp")
	if err != nil {
		res.Gaps = append(res.Gaps, fmt.Sprintf("%s: %v", monitorExportDiag(dir), err))
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	h := sha256.New()
	if _, err = io.Copy(io.MultiWriter(tmp, h), src); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != digest {
		err = fmt.Errorf("exported bytes fail their digest")
	}
	if err != nil {
		res.Gaps = append(res.Gaps, fmt.Sprintf("native file %s (%s): %v", rel, monitorExportDiag(digest), err))
		return
	}
	if err := os.Rename(tmpName, dest); err != nil {
		res.Gaps = append(res.Gaps, fmt.Sprintf("%s: %v", monitorExportDiag(dest), err))
		return
	}
	res.Exported++
}

// exportTeamJournalOriginals walks every stored journal summary event —
// online records and per-issue compressed archives alike — and exports
// each summary's native files from the issue's published original store.
func (s *Server) exportTeamJournalOriginals(res *MonitorExportResult) {
	seen := map[string]bool{}
	visit := func(e p.Event) {
		if e.Kind != p.JournalKind || e.Text == "" || e.Project == "" || e.Issue == "" || seen[e.ID] {
			return
		}
		seen[e.ID] = true
		var sum p.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &sum); err != nil {
			return
		}
		adir := s.artifactDir(e.Project, e.Issue)
		for _, f := range sum.Files {
			if !strings.HasPrefix(f.Rel, "native/") || !artifactDigest(f.Digest) {
				continue
			}
			digest, rel := f.Digest, f.Rel
			s.exportOriginal(res, sum.CLI, digest, rel, func() (io.ReadCloser, error) {
				m, err := openOriginalManifest(adir, digest)
				if err != nil {
					return nil, err
				}
				return s.verifyAndStageOriginal(adir, m)
			})
		}
	}
	s.walkOnlineEvents(visit)
	s.walkIssueArchives(visit)
}

// exportIntakeNativeOriginals walks the private Intake conversation
// records and exports each call's native session files from the
// attachment byte store, verifying the content digest while copying.
func (s *Server) exportIntakeNativeOriginals(res *MonitorExportResult) {
	// exportOriginal verifies the digest while copying, so a plain open of
	// the attachment store's digest-addressed file is enough here.
	root := filepath.Join(s.root, intakeArchiveRoot, "conversations")
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			res.Gaps = append(res.Gaps, fmt.Sprintf("intake archive: %v", err))
		}
		return
	}
	seen := map[string]bool{}
	for _, conv := range entries {
		if !conv.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, conv.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(root, conv.Name(), f.Name()))
			if err != nil {
				continue
			}
			var rec p.IntakeRecord
			if json.Unmarshal(b, &rec) != nil || rec.Call == nil {
				continue
			}
			for _, en := range rec.Call.Native {
				if !strings.HasPrefix(en.Rel, "native/") || !p.ValidIntakeDigest(en.Digest) || seen[en.Digest] {
					continue
				}
				seen[en.Digest] = true
				digest, rel := en.Digest, en.Rel
				attachments := intakeAttachmentsDir(s.root)
				s.exportOriginal(res, rec.Call.CLI, digest, rel, func() (io.ReadCloser, error) {
					f, _, err := openRegularNoFollow(filepath.Join(attachments, digest))
					return f, err
				})
			}
		}
	}
}

// walkOnlineEvents visits every stored online event record.
func (s *Server) walkOnlineEvents(visit func(p.Event)) {
	root := filepath.Join(s.root, "events")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, dir.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(root, dir.Name(), f.Name()))
			if err != nil {
				continue
			}
			var e p.Event
			if json.Unmarshal(b, &e) == nil {
				visit(e)
			}
		}
	}
}

// walkIssueArchives visits every event kept in a per-issue compressed
// archive, so a full rescan after compression still exports any original
// whose export copy was lost.
func (s *Server) walkIssueArchives(visit func(p.Event)) {
	root := filepath.Join(s.root, "issuearchive")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(root, dir.Name(), issueArchiveFile)
		a, ok, err := loadArchiveLenient(path)
		if err != nil || !ok {
			continue
		}
		for _, e := range a.Events {
			visit(e)
		}
	}
}

// monitorExportDiag bounds a diagnostic path to the Server-relative form,
// so a managed root that fills the line never leaks absolute paths.
func monitorExportDiag(path string) string {
	return filepath.ToSlash(path)
}

// monitorNativeRel accepts only the managed native-file shape: exactly the
// "native/" prefix plus plain slash-separated names — no traversal, no
// spaces, no absolute or empty segments.
func monitorNativeRel(rel string) bool {
	if !publishedRel(rel) || !strings.HasPrefix(rel, "native/") {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, " \t\r\n") {
			return false
		}
	}
	return true
}
