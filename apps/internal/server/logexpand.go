package server

// On-demand original/body reads for the #639 index. A list or metadata
// page never touches these paths; expanding one event verifies the
// package header/scope, decodes only the segment(s) holding that event's
// body, checks the event fingerprint, and reports a corrupt or missing
// source as an explicit failure with its bounded scope.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// decodeSegmentTracked is the single server-side segment decode entry
// point; the counter lets tests and acceptance verify that an ordinary
// index list decodes zero segments while an expansion decodes only the
// segment that holds the requested body.
func (s *Server) decodeSegmentTracked(path string, seg archiveSegment) (segmentBody, error) {
	s.logSegmentDecodes.Add(1)
	return decodeSegment(path, seg)
}

// LogSegmentDecodes reports how many segment files this Server decoded
// through the #639 read/rebuild paths. It is a diagnostic/test hook,
// never part of the HTTP contract.
func (s *Server) LogSegmentDecodes() int64 { return s.logSegmentDecodes.Load() }

// ResetLogSegmentDecodes resets the decode counter for one measurement.
func (s *Server) ResetLogSegmentDecodes() { s.logSegmentDecodes.Store(0) }

// loadArchiveIndexView validates an archive enough to select events and
// locate their bodies without decoding unrelated segment files: full
// gzip stream CRC, header scope/phase, path hash, duplicate IDs and
// fingerprints of every inline event. Segment bodies are verified when
// (and only when) that segment is decoded on expansion/search/rebuild.
func loadArchiveIndexView(path string) (issueArchive, bool, error) {
	a, ok, err := loadArchiveHeader(path)
	if err != nil || !ok {
		return issueArchive{}, ok, err
	}
	if base := filepath.Base(filepath.Dir(path)); base != "" && base != hash(a.Project, a.Issue) {
		return issueArchive{}, false, fmt.Errorf("archive header scope %s#%s does not match its path", p.Diagnostic(a.Project), p.Diagnostic(a.Issue))
	}
	if len(a.Events) > len(a.Prints) {
		return issueArchive{}, false, fmt.Errorf("archive fingerprints cover %d of %d events", len(a.Prints), len(a.Events))
	}
	segIDs := map[string]string{}
	for _, seg := range a.Segments {
		if !segFileNumValid(seg.File) {
			return issueArchive{}, false, fmt.Errorf("archive segment name %q is not a managed segment", p.Diagnostic(seg.File))
		}
		for _, id := range seg.IDs {
			if prev, dup := segIDs[id]; dup {
				return issueArchive{}, false, fmt.Errorf("event %s listed in segments %s and %s", p.Diagnostic(id), p.Diagnostic(prev), p.Diagnostic(seg.File))
			}
			segIDs[id] = seg.File
		}
	}
	seen := map[string]bool{}
	for i := range a.Events {
		e := a.Events[i]
		if seen[e.ID] {
			return issueArchive{}, false, fmt.Errorf("archive event %s duplicated", p.Diagnostic(e.ID))
		}
		seen[e.ID] = true
		if e.Project != a.Project || e.Issue != a.Issue {
			return issueArchive{}, false, fmt.Errorf("archive event %s out of the header scope", p.Diagnostic(e.ID))
		}
		fp, ok := a.Prints[e.ID]
		if !ok || fp == "" {
			return issueArchive{}, false, fmt.Errorf("archive event %s unfingerprinted", p.Diagnostic(e.ID))
		}
		stripped := (e.Kind == "model_in" || e.Kind == "model_out") && e.Text == ""
		inSegment := e.Text == "" && segIDs[e.ID] != ""
		if !stripped && !inSegment && fp != eventFingerprint(e) {
			return issueArchive{}, false, fmt.Errorf("archive event %s fingerprint mismatch", p.Diagnostic(e.ID))
		}
	}
	// Every header-listed segment ID must name an event in the archive.
	for id := range segIDs {
		if !seen[id] {
			return issueArchive{}, false, fmt.Errorf("segment lists unknown event %s", p.Diagnostic(id))
		}
	}
	return a, true, nil
}

func eventInSegment(a issueArchive, id string) (archiveSegment, bool) {
	for _, seg := range a.Segments {
		for _, sid := range seg.IDs {
			if sid == id {
				return seg, true
			}
		}
	}
	return archiveSegment{}, false
}

func (s *Server) reattachArchivedEvent(ctx context.Context, project, issue string, a *issueArchive, stored p.Event) (p.Event, error) {
	if err := ctx.Err(); err != nil {
		return p.Event{}, err
	}
	e := stored
	if e.Text == "" {
		if seg, ok := eventInSegment(*a, e.ID); ok {
			if err := ctx.Err(); err != nil {
				return p.Event{}, err
			}
			body, err := s.decodeSegmentTracked(filepath.Join(s.segDir(project, issue), seg.File), seg)
			if err != nil {
				return p.Event{}, fmt.Errorf("工单归档损坏 %s#%s segment %s: %s", p.Diagnostic(project), p.Diagnostic(issue), p.Diagnostic(seg.File), Safe(err))
			}
			text, ok := body.Bodies[e.ID]
			if !ok {
				return p.Event{}, fmt.Errorf("工单归档损坏 %s#%s: segment %s misses body %s", p.Diagnostic(project), p.Diagnostic(issue), p.Diagnostic(seg.File), p.Diagnostic(e.ID))
			}
			e.Text = text
		}
	}
	stripped := (e.Kind == "model_in" || e.Kind == "model_out") && e.Text == ""
	if fp, ok := a.Prints[e.ID]; ok && fp != "" && !stripped && fp != eventFingerprint(e) {
		return p.Event{}, fmt.Errorf("工单归档损坏 %s#%s: archive event %s fingerprint mismatch", p.Diagnostic(project), p.Diagnostic(issue), p.Diagnostic(e.ID))
	}
	return e, nil
}

// readArchivedEventFromDisk reads one archived event's full body without
// decoding unrelated segments.
func (s *Server) readArchivedEventFromDisk(ctx context.Context, project, issue, id string) (p.Event, issueArchive, error) {
	apath := filepath.Join(s.iaDir(project, issue), issueArchiveFile)
	a, have, err := loadArchiveIndexView(apath)
	if err != nil {
		return p.Event{}, issueArchive{}, fmt.Errorf("工单归档损坏 %s#%s: %s", p.Diagnostic(project), p.Diagnostic(issue), Safe(err))
	}
	if !have {
		return p.Event{}, issueArchive{}, ErrLogEventNotFound
	}
	if a.Project != project || a.Issue != issue {
		return p.Event{}, issueArchive{}, fmt.Errorf("工单归档损坏: archive scope mismatch")
	}
	for i := range a.Events {
		if a.Events[i].ID != id {
			continue
		}
		e, err := s.reattachArchivedEvent(ctx, project, issue, &a, a.Events[i])
		if err != nil {
			return p.Event{}, issueArchive{}, err
		}
		return e, a, nil
	}
	return p.Event{}, issueArchive{}, ErrLogEventNotFound
}

// readOnlineEventFile reads one managed online record, refusing any
// path component that could escape the record directory.
func (s *Server) readOnlineEventFile(project, issue, file string) (p.Event, error) {
	if file == "" || filepath.Base(file) != file {
		return p.Event{}, errors.New("invalid online record name")
	}
	b, err := os.ReadFile(filepath.Join(s.logdir(project, issue), file))
	if err != nil {
		return p.Event{}, err
	}
	var e p.Event
	if err = json.Unmarshal(b, &e); err != nil {
		return p.Event{}, fmt.Errorf("online event corrupt: %s", Safe(err))
	}
	if e.Project != project || e.Issue != issue {
		return p.Event{}, errors.New("online event out of scope")
	}
	return e, nil
}

// readAuditEventFile reads one unrouted audit file.
func (s *Server) readAuditEventFile(file string) (p.Event, error) {
	if file == "" || filepath.Base(file) != file {
		return p.Event{}, errors.New("invalid audit record name")
	}
	b, err := os.ReadFile(filepath.Join(s.auditLogDir(), file))
	if err != nil {
		return p.Event{}, err
	}
	var e p.Event
	if err = json.Unmarshal(b, &e); err != nil {
		return p.Event{}, fmt.Errorf("audit event corrupt: %s", Safe(err))
	}
	return e, nil
}

// projectLogEvent attaches the same read-only projections the legacy
// query sets (archive phase, artifact/original content status). A journal
// summary's own body is further projected to the caller's visibility (#1194):
// an ordinary caller never receives the admin-only credential-selection
// citation an admin caller and the stored event keep.
func (s *Server) projectLogEvent(ctx context.Context, e p.Event, phase string) p.Event {
	e.ArchivePhase = phase
	if e.Kind == "artifact" && len(e.To) == 64 && e.Project != "" && e.Issue != "" {
		e.ArtifactStatus, e.ArtifactPinned = artifactProjection(s.artifactDir(e.Project, e.Issue), e.To)
	}
	if e.Kind == p.OriginalKind && len(e.To) == 64 && e.Project != "" && e.Issue != "" {
		e.ArtifactStatus = originalStatus(s.artifactDir(e.Project, e.Issue), e.To)
	}
	e = s.publicEventReferences(ctx, e)
	e.Text = s.publicJournalBody(ctx, e.Project, e.Issue, e.Kind, e.Text)
	return e
}

// expandLogRow loads the full authoritative body for one indexed row.
// It prefers the row's recorded source and falls back to the issue
// archive when an online file was reclaimed by a concurrent archive
// switch; any mismatch is an explicit error, never a substitute body.
func (s *Server) expandLogRow(ctx context.Context, r logIndexRow) (p.Event, error) {
	if err := ctx.Err(); err != nil {
		return p.Event{}, err
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	return s.expandLogRowLocked(ctx, r)
}

func (s *Server) expandLogRowLocked(ctx context.Context, r logIndexRow) (p.Event, error) {
	if err := ctx.Err(); err != nil {
		return p.Event{}, err
	}
	switch r.Source {
	case "online":
		e, err := s.readOnlineEventFile(r.Project, r.Issue, r.SourceFile)
		if err == nil {
			if r.Fingerprint != "" && eventFingerprint(e) != r.Fingerprint {
				return p.Event{}, fmt.Errorf("event ID conflict: %s", r.ID)
			}
			return s.projectLogEvent(ctx, e, "online"), nil
		}
		if !os.IsNotExist(err) {
			return p.Event{}, err
		}
		// The online source was packed concurrently: fall through to the
		// archive, the authoritative moved original.
		fallthrough
	case "archive":
		e, a, err := s.readArchivedEventFromDisk(ctx, r.Project, r.Issue, r.ID)
		if err != nil {
			return p.Event{}, err
		}
		phase := a.Phase
		if r.Reduced || (a.Phase == "compacted" && len(a.Reduced) == 0) {
			phase = "compacted"
		}
		return s.projectLogEvent(ctx, e, phase), nil
	case "auditlog":
		e, err := s.readAuditEventFile(r.SourceFile)
		if err != nil {
			return p.Event{}, err
		}
		if r.Fingerprint != "" && eventFingerprint(e) != r.Fingerprint {
			return p.Event{}, fmt.Errorf("event ID conflict: %s", r.ID)
		}
		return s.projectLogEvent(ctx, e, "online"), nil
	default:
		return p.Event{}, fmt.Errorf("unknown log source %q for event %s", p.Diagnostic(r.Source), p.Diagnostic(r.ID))
	}
}

// logAttachment describes one content attachment an event references.
type logAttachment struct {
	Digest   string
	Path     string
	Kind     string
	Status   string
	Pinned   bool
	Size     int64
	Manifest *p.OriginalManifest
	Source   string // online, original, archive, expired, missing, corrupt
}

func (s *Server) eventAttachments(e p.Event) []logAttachment {
	if e.Project == "" || e.Issue == "" || !isPublishedKind(e.Kind) || !artifactDigest(e.To) {
		return nil
	}
	adir := s.artifactDir(e.Project, e.Issue)
	att := logAttachment{Digest: e.To, Path: e.Text, Kind: e.Kind, Source: e.Kind}
	if e.Kind == "artifact" {
		att.Status, att.Pinned = artifactProjection(adir, e.To)
		att.Source = "artifact"
		if info, err := os.Stat(filepath.Join(adir, e.To)); err == nil && info.Mode().IsRegular() {
			att.Size = info.Size()
		}
		return []logAttachment{att}
	}
	// A streamed original: read and validate the manifest for the locator,
	// but never copy the body into the log response.
	att.Source = "original"
	att.Status = originalStatus(adir, e.To)
	if m, err := openOriginalManifest(adir, e.To); err == nil {
		mm := m
		att.Manifest = &mm
		att.Size = m.Size
	} else if errors.Is(err, os.ErrNotExist) {
		att.Status = "missing"
	} else {
		att.Status = "corrupt"
	}
	return []logAttachment{att}
}

// protocolAttachments projects the server attachment view onto the
// exact protocol shape, giving each digest its authenticated download
// URL within the same scope.
func (s *Server) protocolAttachments(e p.Event) []p.LogAttachment {
	atts := s.eventAttachments(e)
	if len(atts) == 0 {
		return nil
	}
	out := make([]p.LogAttachment, 0, len(atts))
	for _, a := range atts {
		out = append(out, p.LogAttachment{
			Digest: a.Digest, Kind: a.Kind, Path: a.Path, Status: a.Status,
			Pinned: a.Pinned, Size: a.Size,
			DownloadURL: p.LogArtifactURL(e.Project, e.Issue, a.Digest),
		})
	}
	return out
}
