package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Immutable archive entries are also the receipt for repeated submissions.
// Ordered filenames preserve ingestion order; event IDs are scoped to claims.
// walkEntries reads one archive directory's JSON records in filename
// order, handing each decoded record to visit. A missing directory is an
// empty read; a file that fails to parse fails the whole read — no
// partial success.
func walkEntries[T any](dir string, visit func(T)) error {
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range files {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		var row T
		if err = json.Unmarshal(b, &row); err != nil {
			return err
		}
		visit(row)
	}
	return nil
}

// entries collects the whole directory, for readers that want every
// record in one slice (the board).
func entries[T any](dir string) ([]T, error) {
	rows := []T{}
	err := walkEntries(dir, func(row T) { rows = append(rows, row) })
	if err != nil {
		return nil, err
	}
	return rows, nil
}
func recordPath(dir, id string) string {
	return filepath.Join(dir, fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), hash(id)))
}
func (s *Server) record(dir, id string, v any) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return s.atomicWrite(recordPath(dir, id), v)
}
func (s *Server) logdir(name, id string) string {
	return filepath.Join(s.root, "events", hash(name, id))
}

type origin struct {
	Project, Issue string
	Profiles       map[string]p.Profile
}

func profile(profiles map[string]p.Profile, role, agent string) *p.Profile {
	if v, ok := profiles[agent]; role == "worker" && ok && v.ID != "" {
		return &v
	}
	return nil
}

func (s *Server) Log(ctx context.Context, key string, event p.Event) error {
	if err := s.archiveEvent(key, event); err != nil {
		return err
	}
	if event.ID == "node.finish" && event.Agent == "runner" && event.Role == "runner" && event.Kind == "decision" {
		s.rememberReady(ctx, key, event)
	}
	// Update the lease after archiveEvent releases the archive lock.
	// A deduplicated replay can retry a failed binding write.
	if event.Kind == "profile" {
		s.bindRegisteredMember(key, event)
	}
	if event.Agent == "team" && event.Role == "system" && event.Kind == "start" {
		return s.started(key)
	}
	if event.Agent == "lead" && event.Role == "lead" && event.Kind == "answered" && event.To != "" {
		s.setQuestion(key, event.To, "")
	}
	return nil
}

// sameTeamEvent compares the fields the Team authors, including the
// structured collaboration facts (session marker, delegation round, member
// identity, commits, candidate, linked review round). The Server fills ID,
// Time and Profile itself, so a replay is judged on exactly what the Team
// sent: an event ID resent with a differing fact is a conflict, never a
// silent replacement.
func sameTeamEvent(a, b p.Event) bool {
	if a.Agent != b.Agent || a.Role != b.Role || a.Kind != b.Kind ||
		a.To != b.To || a.Text != b.Text ||
		a.Session != b.Session || a.Delegation != b.Delegation ||
		a.ReviewRound != b.ReviewRound || a.Candidate != b.Candidate ||
		a.WorkerDigest != b.WorkerDigest ||
		a.Call != b.Call || a.Provider != b.Provider || a.Model != b.Model ||
		a.Result != b.Result || a.PR != b.PR {
		return false
	}
	if (a.Audit == nil) != (b.Audit == nil) || (a.Audit != nil && *a.Audit != *b.Audit) {
		return false
	}
	if (a.WorkerSource == nil) != (b.WorkerSource == nil) ||
		(a.WorkerSource != nil && *a.WorkerSource != *b.WorkerSource) {
		return false
	}
	if !slices.Equal(a.Commits, b.Commits) {
		return false
	}
	if (a.Member == nil) != (b.Member == nil) {
		return false
	}
	return a.Member == nil || *a.Member == *b.Member
}
func (s *Server) archiveEvent(key string, event p.Event) error {
	// Archive is a read-only, server-side projection: a posted value is
	// never stored, so a client can never forge its own archival state or
	// forge structured audit facts through the claim log path.
	event.ArchivePhase = ""
	event.Audit = nil
	b, e := os.ReadFile(filepath.Join(s.root, "origins", hash(key)))
	if os.IsNotExist(e) {
		return ErrStale
	}
	if e != nil {
		return e
	}
	var target origin
	if e = json.Unmarshal(b, &target); e != nil {
		return e
	}
	if _, ok := s.projects[target.Project]; !ok {
		return ErrStale
	}
	if event.ID == "" || event.Kind == "" {
		return errors.New("missing event identifier or kind")
	}
	// A non-empty session marker must be this claim's own: the marker is
	// what ties one run's events together, so a foreign or stale one would
	// cross-link two runs' members in the display. Older runners record no
	// marker at all; their events stay unattributed history, never refused.
	if event.Session != "" && event.Session != p.RunSession(key) {
		return errors.New("event session does not match this claim")
	}
	// A genuine publish — artifact or streamed original — carries a
	// lowercase 64-hex content digest and a managed relative path: an
	// untrusted string never enters a pending-flag name or any archive
	// metadata path. Legacy text-only artifact records without any
	// digest stay valid history.
	if isPublishedKind(event.Kind) && event.To != "" && (!artifactDigest(event.To) || !publishedRel(event.Text)) {
		return errors.New("published event needs a lowercase 64-hex digest and a path")
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	dir := s.logdir(target.Project, target.Issue)
	id := hash(key, event.ID)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	path := filepath.Join(dir, id+".json")
	if b, e := os.ReadFile(path); e == nil {
		var old p.Event
		if e = json.Unmarshal(b, &old); e != nil {
			return e
		}
		if !sameTeamEvent(old, event) {
			return errors.New("event ID conflict")
		}
		// The online copy may itself be residue over an archived original:
		// the verdict is completed against the archive's own fingerprint,
		// so a replay matching only the residue can never mask a
		// conflict with the archived record.
		if a, have, e := loadArchive(filepath.Join(s.iaDir(target.Project, target.Issue), issueArchiveFile)); e != nil {
			return e
		} else if have {
			if fp, ok := a.Prints[id]; ok && fp != eventFingerprint(event) {
				return errors.New("event ID conflict")
			}
		}
		// The normal resend entry confirms the in-scope original's
		// content before it confirms anything: no pending flag lifts and
		// no replay dedupes until the stored original has passed the
		// full streamed verification — a damaged package fails here,
		// recoverably.
		if e := s.verifyScopeOriginal(s.artifactDir(target.Project, target.Issue), event); e != nil {
			return e
		}
		// A replay confirms exactly this event's artifact identity: only
		// the same digest, path, session and authored event ID lift their
		// pending flag — a same-ID conflict never reaches here and never
		// lifts one.
		if isPublishedKind(old.Kind) && artifactDigest(old.To) && old.Text != "" {
			if e := clearArtifactPending(s.artifactDir(target.Project, target.Issue), old.To, old.Text, event.Session, event.ID); e != nil {
				s.issueArchNote("artifact pending "+target.Project+"#"+target.Issue, e)
			}
		}
		s.recordTeamStorageDiagnostic(old)
		return nil
	} else if !os.IsNotExist(e) {
		return e
	}
	// The record may already live in the compressed archive; a replay is
	// still a dedupe and a differing same-ID event still a conflict there.
	if dedup, e := s.lookupArchived(s.iaDir(target.Project, target.Issue), id, event); e != nil {
		return e
	} else if dedup {
		// An archived replay is still a confirmation of exactly this
		// event's artifact identity — and of its stored original's
		// content, verified streamed before the confirmation, the same
		// gate the online replay and the first archive pass through.
		if e := s.verifyScopeOriginal(s.artifactDir(target.Project, target.Issue), event); e != nil {
			return e
		}
		// Its pending flag lifts like the online replay's — the same
		// digest, path, session and authored event ID, never another
		// publish's.
		if isPublishedKind(event.Kind) && artifactDigest(event.To) && event.Text != "" {
			if e := clearArtifactPending(s.artifactDir(target.Project, target.Issue), event.To, event.Text, event.Session, event.ID); e != nil {
				s.issueArchNote("artifact pending "+target.Project+"#"+target.Issue, e)
			}
		}
		return nil
	}
	if event.Time == "" {
		event.Time = s.now().UTC().Format(time.RFC3339Nano)
	} else {
		event.Time = utcEventTime(event.Time)
	}
	if err := s.validateWorkerProgressEvent(key, target, event); err != nil {
		return err
	}
	// First archival confirms the original's content too: the streamed
	// verification must pass before the event becomes durable and the
	// pending protection ends — a failing original leaves the source
	// recoverable for a fixed-and-resent package.
	if e := s.verifyScopeOriginal(s.artifactDir(target.Project, target.Issue), event); e != nil {
		return e
	}
	event.Profile = s.memberProfile(key, target.Profiles, event.Role, event.Agent)
	event.Project, event.Issue = target.Project, target.Issue
	authored := event.ID
	event.ID = id
	if err := s.atomicWrite(path, event); err != nil {
		return err
	}
	s.recordTeamStorageDiagnostic(event)
	// The index projection is updated best-effort after the authoritative
	// record is durable: a projection failure leaves an explicit dirty
	// marker, never a lost log record or a silent stale answer.
	s.indexOnlineEvent(event, "online", filepath.Base(path))
	// The artifact event is now durably archived: its pending protection
	// is lifted — exactly this publish's digest, path, session and
	// authored event ID, never a merely similar publish — so the digest
	// becomes reclaimable under its category's retention. Only this
	// persistence — never the Team's log attempt alone — ends the pending
	// state.
	if isPublishedKind(event.Kind) && artifactDigest(event.To) && event.Text != "" {
		if err := clearArtifactPending(s.artifactDir(target.Project, target.Issue), event.To, event.Text, event.Session, authored); err != nil {
			s.issueArchNote("artifact pending "+target.Project+"#"+target.Issue, err)
		}
	}
	// Replays returned above. Only a newly durable event changes the view.
	s.notifyEvents(target.Project, target.Issue)
	return nil
}
func (s *Server) Logs(ctx context.Context, name, id string) ([]p.Event, error) {
	return s.LogsQuery(ctx, p.LogQuery{Project: name, Issue: id})
}

// LogsQuery scans immutable records in filename order. Keep at most
// twice the requested number of matching bodies between stable sorts.
// Never allocate from an unchecked, potentially huge client limit. The
// archive lock serializes the read with the archival sweep, so a query
// can never see an event twice — once online, once already packed — or
// miss one mid-reclaim.
func (s *Server) LogsQuery(ctx context.Context, q p.LogQuery) ([]p.Event, error) {
	return s.logsQuery(ctx, q, nil)
}

func (s *Server) logsQuery(ctx context.Context, q p.LogQuery, filter func(p.Event) bool) ([]p.Event, error) {
	if _, ok := s.projects[q.Project]; q.Project != "" && !ok {
		return nil, errors.New("unknown project")
	}
	es := []p.Event{}
	var scanErr error
	s.archive.Lock()
	defer s.archive.Unlock()
	keepNewest := func() {
		sort.SliceStable(es, func(a, b int) bool {
			x, _ := time.Parse(time.RFC3339Nano, es[a].Time)
			y, _ := time.Parse(time.RFC3339Nano, es[b].Time)
			return x.Before(y)
		})
		if q.Limit > 0 && len(es) > q.Limit {
			es = slices.Delete(es, 0, len(es)-q.Limit)
		}
	}
	add := func(e p.Event, status string) {
		if scanErr != nil || (filter != nil && !filter(e)) {
			return
		}
		// Archive is a read-only, server-side projection: set here, never
		// taken from a stored or posted record. An artifact event also
		// carries its digest's live retention state the console shows.
		e.ArchivePhase = status
		if e.Kind == "artifact" && len(e.To) == 64 && e.Project != "" && e.Issue != "" {
			// The one projection the log query and the collaboration view
			// share: the display status is the digest's real content state,
			// the pinned flag only the explicit long-term decision — an
			// internal "keep" never masks compression, corruption or loss.
			e.ArtifactStatus, e.ArtifactPinned = artifactProjection(s.artifactDir(e.Project, e.Issue), e.To)
		}
		if e.Kind == p.OriginalKind && len(e.To) == 64 && e.Project != "" && e.Issue != "" {
			// A streamed original has no retention category and no pin: its
			// content state alone is shown, presence without verification —
			// the download does the full digest verification.
			e.ArtifactStatus = originalStatus(s.artifactDir(e.Project, e.Issue), e.To)
		}
		if !q.Match(e) {
			return
		}
		// #1194: the legacy full read projects an admin-only original's
		// content reference and a journal summary's citation list to the
		// caller's visibility before they are returned — an ordinary caller
		// never receives the credential-selection citation. The stored
		// events and every internal filter above stay raw.
		e = s.publicEventReferences(ctx, e)
		e.Text = s.publicJournalBody(ctx, e.Project, e.Issue, e.Kind, e.Text)
		es = append(es, e)
		if q.Limit > 0 && len(es)/2 >= q.Limit {
			keepNewest()
		}
	}
	// mergeIssue serves one issue's record — archived first, in the
	// archive's stored order, then the online directory. An online event
	// the archive already fingerprints is residue: identical authored
	// content is always skipped (a stripped model body or a compacted-
	// away command never resurrects), the same ID with different content
	// is a conflict that fails the whole read instead of silently
	// returning either copy. Judged against the archive's own original
	// fingerprints — the same fields every replay verdict uses — so
	// compaction never changes it, and never against a result index.
	// Events whose stored scope does not match the record's own directory
	// are never new data, whatever they claim.
	mergeIssue := func(a issueArchive, have bool, onlineDir string) error {
		if have {
			if (q.Project != "" && q.Project != a.Project) || (q.Issue != "" && q.Issue != a.Issue) {
				return nil
			}
			// The reduced record a pre-#636 compacted package carried keeps
			// the "compacted" projection whatever the header's phase is now:
			// a missing guardrail kind there is a lost measurement, never a
			// provable zero (recap reads exactly this phase). Events of
			// complete records follow the header phase and stay provable.
			var reduced map[string]bool
			if len(a.Reduced) != 0 {
				reduced = make(map[string]bool, len(a.Reduced))
				for _, id := range a.Reduced {
					reduced[id] = true
				}
			}
			for _, e := range a.Events {
				status := a.Phase
				if reduced[e.ID] {
					status = "compacted"
				}
				add(e, status)
			}
			if scanErr != nil {
				return scanErr
			}
		}
		if err := walkEntries(onlineDir, func(e p.Event) {
			if scanErr != nil {
				return
			}
			if _, visible := s.projects[e.Project]; !visible {
				return
			}
			if (q.Project != "" && e.Project != q.Project) || (q.Issue != "" && e.Issue != q.Issue) {
				return
			}
			if have && (e.Project != a.Project || e.Issue != a.Issue) {
				return
			}
			if fp, ok := a.Prints[e.ID]; ok {
				if fp != eventFingerprint(e) {
					scanErr = fmt.Errorf("event ID conflict: %s", e.ID)
				}
				return
			}
			add(e, "online")
		}); err != nil {
			return err
		}
		return scanErr
	}
	if q.Project != "" && q.Issue != "" {
		// The compressed archive and the compacted summary join the same
		// query; a corrupt archive fails the read instead of truncating it.
		a, have, err := loadArchive(filepath.Join(s.iaDir(q.Project, q.Issue), issueArchiveFile))
		if err != nil {
			return nil, fmt.Errorf("工单归档损坏: %s", Safe(err))
		}
		if err := mergeIssue(a, have, s.logdir(q.Project, q.Issue)); err != nil {
			return nil, err
		}
	} else {
		// Unscoped search and export walk the union of the online and the
		// issuearchive hash directories, in sorted order — each directory
		// read exactly once, never a path derived from an unverified
		// event. An unconfigured project's archive is filtered, never
		// read and never an error; a hosted project's archive whose header
		// does not match its own hash directory is tampered — a loud
		// error, never a read of a wrong project's content.
		dirs := map[string]bool{}
		for _, root := range []string{filepath.Join(s.root, "events"), filepath.Join(s.root, "issuearchive")} {
			names, err := os.ReadDir(root)
			if err != nil {
				if !os.IsNotExist(err) {
					return nil, err
				}
				continue
			}
			for _, d := range names {
				if d.IsDir() {
					dirs[d.Name()] = true
				}
			}
		}
		hashes := make([]string, 0, len(dirs))
		for h := range dirs {
			hashes = append(hashes, h)
		}
		sort.Strings(hashes)
		for _, h := range hashes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			apath := filepath.Join(s.root, "issuearchive", h, issueArchiveFile)
			head, have, err := loadArchiveHeader(apath)
			if err != nil {
				return nil, fmt.Errorf("工单归档损坏: %s", Safe(err))
			}
			if have {
				if _, hosted := s.projects[head.Project]; !hosted {
					have = false
					head = issueArchive{}
				} else if h != hash(head.Project, head.Issue) {
					return nil, fmt.Errorf("工单归档损坏: archive scope mismatch")
				} else {
					// A hosted record is read in full, event integrity
					// included, before any of its content is served.
					head, _, err = loadArchiveLenient(apath)
					if err != nil {
						return nil, fmt.Errorf("工单归档损坏: %s", Safe(err))
					}
				}
			}
			if err := mergeIssue(head, have, filepath.Join(s.root, "events", h)); err != nil {
				return nil, err
			}
		}
		// Unrouted audit records carry no project/issue (or only a known
		// project) and never belong to an issue. They are visible only to
		// non-issue-scoped queries and only within their known facts: a
		// project filter never matches an unknown project, and an issue
		// filter never matches an unknown issue.
		if err := walkEntries(s.auditLogDir(), func(e p.Event) {
			if scanErr != nil {
				return
			}
			if e.Project != "" && e.Issue != "" {
				return
			}
			if e.Project != "" {
				if _, visible := s.projects[e.Project]; !visible {
					return
				}
			}
			if q.Project != "" && e.Project != q.Project {
				return
			}
			if q.Issue != "" && e.Issue != q.Issue {
				return
			}
			add(e, "online")
		}); err != nil {
			return nil, err
		}
	}
	keepNewest()
	return es, nil
}

// Keep malformed legacy times available to the log integrity view.
func utcEventTime(raw string) string {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return raw
}
