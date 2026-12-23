package protocol

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// LogQuery narrows one archive read: project/issue scope, then exact
// matches on the profile, kind, agent and session each event records, an
// inclusive time window and an optional newest-N limit. The zero query
// is the unfiltered read every existing caller makes.
//
// The additive fields extend the same contract without changing an old
// caller: Page (URL page=1), Cursor and the new filters select the
// index read path; Until is an inclusive upper time bound; Call,
// Provider, Model, Result, PR, Commit and Candidate are exact recorded
// identifiers; Text (URL q) names a scoped authoritative-body search.
// MessageID (URL message_id, alias messageId), Delegation and Digest
// select recorded audit message correlation, delegation round, recorded
// event destination/tool/stage and published original content digest
// respectively. A request using only
// the old parameters (including limit) keeps the legacy full-body read
// path.
type LogQuery struct {
	Project    string
	Issue      string
	Profile    string    // exact recorded profile ID
	Kind       string    // exact event kind
	Agent      string    // exact member or team agent
	Session    string    // exact run marker
	Since      time.Time // inclusive lower bound; zero keeps every clock
	Until      time.Time // inclusive upper bound; zero keeps every clock
	Limit      int       // 0 keeps everything; positive keeps the newest N
	Page       int       // URL page=1: explicit first index page
	Cursor     string    // opaque continuation cursor from a previous LogPage
	Call       string    // exact call identifier (or legacy audit request ID)
	Provider   string    // exact recorded provider label
	Model      string    // exact recorded model label
	Result     string    // exact result label (or legacy audit outcome)
	PR         string    // exact recorded pull-request identifier
	Commit     string    // exact commit SHA (candidate or delivered commits)
	Candidate  string    // exact candidate SHA
	To         string    // exact recorded destination/tool/stage (Event.To)
	Digest     string    // exact published artifact/original content digest
	MessageID  string    // exact recorded audit platform message/receipt id
	Delegation int       // exact recorded delegation round (positive)
	Text       string    // scoped authoritative-body search text (URL q)
}

// The diagnostics state what the parameter needs — a client's raw input
// never comes back in an error message.
var (
	errLogSince       = errors.New("since 需要 RFC3339 时间格式")
	errLogUntil       = errors.New("until 需要 RFC3339 时间格式")
	errLogLimit       = errors.New("limit 需要非负整数")
	errLogPage        = errors.New("page 需要 1")
	errLogRange       = errors.New("until 不能早于 since")
	errLogSearchScope = errors.New("正文搜索需要 project 或 issue 范围")
	errLogDelegation  = errors.New("delegation 需要正整数")
)

// ErrLogCursor reports an invalid, damaged or mismatched continuation
// cursor. The diagnostic never echoes the raw token.
var ErrLogCursor = errors.New("cursor 无效或与查询不匹配")

// ParseLogQuery reads the shared parameters from one request's query.
// An unparseable since/until, a negative or non-numeric limit, an
// unsupported page, a bad range, a malformed cursor or a body search
// without a project/issue scope is an error; an absent or empty
// parameter filters nothing and limit zero is unlimited.
func ParseLogQuery(v url.Values) (LogQuery, error) {
	q := LogQuery{
		Project:   v.Get("project"),
		Issue:     v.Get("issue"),
		Profile:   v.Get("profile"),
		Kind:      v.Get("kind"),
		Agent:     v.Get("agent"),
		Session:   v.Get("session"),
		Call:      v.Get("call"),
		Provider:  v.Get("provider"),
		Model:     v.Get("model"),
		Result:    v.Get("result"),
		PR:        v.Get("pr"),
		Commit:    v.Get("commit"),
		Candidate: v.Get("candidate"),
		To:        v.Get("to"),
		Digest:    v.Get("digest"),
		MessageID: v.Get("message_id"),
		Text:      v.Get("q"),
		Cursor:    v.Get("cursor"),
	}
	if q.MessageID == "" {
		q.MessageID = v.Get("messageId")
	}
	if raw := v.Get("delegation"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return q, errLogDelegation
		}
		q.Delegation = n
	}
	if raw := v.Get("since"); raw != "" {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return q, errLogSince
		}
		q.Since = at
	}
	if raw := v.Get("until"); raw != "" {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return q, errLogUntil
		}
		q.Until = at
	}
	if !q.Since.IsZero() && !q.Until.IsZero() && q.Until.Before(q.Since) {
		return q, errLogRange
	}
	if raw := v.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return q, errLogLimit
		}
		q.Limit = n
	}
	if raw := v.Get("page"); raw != "" {
		if raw != "1" {
			return q, errLogPage
		}
		q.Page = 1
	}
	if raw := v.Get("cursor"); raw != "" {
		if _, err := DecodeLogCursor(raw); err != nil {
			return q, err
		}
	}
	if q.Text != "" && q.Project == "" && q.Issue == "" {
		return q, errLogSearchScope
	}
	return q, nil
}

// UsesIndex reports whether the query explicitly asks for the index read
// path: an explicit page marker, a continuation cursor, an upper time
// bound or any additive identifier/body filter. A request using only the
// old parameters — including limit — keeps the legacy full-body read.
func (q LogQuery) UsesIndex() bool {
	return q.Page > 0 || q.Cursor != "" || !q.Until.IsZero() ||
		q.Call != "" || q.Provider != "" || q.Model != "" ||
		q.Result != "" || q.PR != "" || q.Commit != "" ||
		q.Candidate != "" || q.To != "" || q.Digest != "" || q.MessageID != "" ||
		q.Delegation > 0 || q.Text != ""
}

// Match reports whether one event passes the metadata constraints and
// the time bounds. A bound keeps events at or after since / at or before
// until — the boundaries themselves included — so an event whose
// recorded clock is not RFC3339 stays out only when a bound was actually
// asked; without one, history with broken clocks is still served exactly
// as before. Text is an authoritative-body search handled by the
// archive/index reader, never by matching an event's stored summary.
//
// The additive identifier filters match only recorded facts: Call and
// Result fall back to the legacy Audit.RequestID and Audit.Outcome when
// the event carries no explicit field; Provider, Model, PR and Candidate
// match only their own explicit fields; Commit matches the recorded
// candidate or any delivered commit SHA. No filter is inferred from
// Session, Profile or free text, so an old event missing a field never
// matches that filter while remaining visible without it.
func (q LogQuery) Match(e Event) bool {
	if q.Profile != "" && (e.Profile == nil || e.Profile.ID != q.Profile) {
		return false
	}
	if q.Kind != "" && e.Kind != q.Kind {
		return false
	}
	if q.Agent != "" && e.Agent != q.Agent {
		return false
	}
	if q.Session != "" && e.Session != q.Session {
		return false
	}
	if q.Call != "" {
		if e.Call != "" {
			if e.Call != q.Call {
				return false
			}
		} else if e.Audit == nil || e.Audit.RequestID != q.Call {
			return false
		}
	}
	if q.Provider != "" && e.Provider != q.Provider {
		return false
	}
	if q.Model != "" && e.Model != q.Model {
		return false
	}
	if q.Result != "" {
		if e.Result != "" {
			if e.Result != q.Result {
				return false
			}
		} else if e.Audit == nil || e.Audit.Outcome != q.Result {
			return false
		}
	}
	if q.PR != "" && e.PR != q.PR {
		return false
	}
	if q.Candidate != "" && e.Candidate != q.Candidate {
		return false
	}
	if q.Commit != "" && e.Candidate != q.Commit && !slices.Contains(e.Commits, q.Commit) {
		return false
	}
	if q.Digest != "" && !((e.Kind == "artifact" || e.Kind == OriginalKind) && e.To == q.Digest) {
		return false
	}
	if q.MessageID != "" && (e.Audit == nil || e.Audit.MessageID != q.MessageID) {
		return false
	}
	if q.Delegation > 0 && e.Delegation != q.Delegation {
		return false
	}
	if q.To != "" && e.To != q.To {
		return false
	}
	if !q.Since.IsZero() {
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil || at.Before(q.Since) {
			return false
		}
	}
	if !q.Until.IsZero() {
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil || at.After(q.Until) {
			return false
		}
	}
	return true
}

// LogKey is the canonical total order of log events: their recorded
// instant first (an unparseable clock sorts as the zero instant, never
// dropped), then project, issue and event identity so ties never depend
// on scan or arrival order.
type LogKey struct {
	At             time.Time
	Project, Issue string
	ID             string
}

// LogEventKey derives the canonical order key of one event.
func LogEventKey(e Event) LogKey {
	at, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		at = time.Time{}
	} else {
		at = at.UTC()
	}
	return LogKey{At: at, Project: e.Project, Issue: e.Issue, ID: e.ID}
}

// Before reports whether k sorts strictly before o.
func (k LogKey) Before(o LogKey) bool {
	if !k.At.Equal(o.At) {
		return k.At.Before(o.At)
	}
	if k.Project != o.Project {
		return k.Project < o.Project
	}
	if k.Issue != o.Issue {
		return k.Issue < o.Issue
	}
	return k.ID < o.ID
}

// Equal reports whether two order keys name the same position.
func (k LogKey) Equal(o LogKey) bool {
	return k.At.Equal(o.At) && k.Project == o.Project && k.Issue == o.Issue && k.ID == o.ID
}

const logCursorVersion = 1

// LogCursor is the decoded continuation token. It pins the coverage
// snapshot and the last returned event's canonical key together with the
// filter fingerprint, so concurrent writes or archive transitions never
// shift an older page and a cursor cannot silently serve another query.
type LogCursor struct {
	V        int       `json:"v"`
	Snapshot string    `json:"snapshot"`
	Through  time.Time `json:"through,omitzero"`
	Filter   string    `json:"filter,omitempty"`
	At       string    `json:"at"`
	Project  string    `json:"project,omitempty"`
	Issue    string    `json:"issue,omitempty"`
	ID       string    `json:"id"`
}

// EncodeLogCursor serializes one cursor as an opaque URL-safe token.
func EncodeLogCursor(c LogCursor) string {
	c.V = logCursorVersion
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeLogCursor parses and structurally validates an opaque cursor.
// Any damaged token fails with ErrLogCursor without echoing the input.
func DecodeLogCursor(raw string) (LogCursor, error) {
	var c LogCursor
	if raw == "" || len(raw) > 8192 {
		return c, ErrLogCursor
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) > 4096 {
		return c, ErrLogCursor
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, ErrLogCursor
	}
	if c.V != logCursorVersion || c.Snapshot == "" || c.ID == "" || c.At == "" {
		return c, ErrLogCursor
	}
	if _, err := time.Parse(time.RFC3339Nano, c.At); err != nil {
		return c, ErrLogCursor
	}
	return c, nil
}

// Key returns the canonical position after which the next page starts.
func (c LogCursor) Key() LogKey {
	at, err := time.Parse(time.RFC3339Nano, c.At)
	if err != nil {
		at = time.Time{}
	}
	return LogKey{At: at.UTC(), Project: c.Project, Issue: c.Issue, ID: c.ID}
}

// LogCoverage is the scope an index page was selected from: Snapshot
// identifies the consistency generation and Through is the UTC instant
// that generation covers. A cursor pins both across pages.
type LogCoverage struct {
	Snapshot string    `json:"snapshot,omitempty"`
	Through  time.Time `json:"through,omitzero"`
}

// LogGap reports one bounded, redacted scope that was not scanned or
// could not be read. Its presence means the result is not complete.
type LogGap struct {
	Scope  string `json:"scope"`
	Reason string `json:"reason"`
	// From and To bound the affected time range when the archive itself
	// proves it (a launch's own StartedAt/EndedAt, a record's own time),
	// RFC3339. An unknown boundary stays empty: a query or scan time never
	// substitutes for an unproven boundary, and an empty pair means the
	// gap's time range is simply unknown.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// LogOrigin locates the authoritative storage of one event body or
// published content without exposing a server filesystem path.
type LogOrigin struct {
	Storage     string `json:"storage"` // online, archive, segment, artifact, original or missing
	Phase       string `json:"phase,omitempty"`
	Archive     string `json:"archive,omitempty"`
	Segment     string `json:"segment,omitempty"`
	Digest      string `json:"digest,omitempty"`
	Path        string `json:"path,omitempty"`
	Size        int64  `json:"size,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
}

// LogAttachment is one published artifact or streamed original an event
// directly references, with its recorded retention state and managed
// download entry.
type LogAttachment struct {
	Digest      string `json:"digest"`
	Kind        string `json:"kind,omitempty"`
	Path        string `json:"path,omitempty"`
	Status      string `json:"status,omitempty"`
	Pinned      bool   `json:"pinned,omitempty"`
	Size        int64  `json:"size,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
}

// LogItem is one index-list projection: the event's metadata (with Text
// omitted when the body lives in an archive/segment/original), a bounded
// summary from the index, and the locator needed to expand it. The
// embedded Event keeps the existing JSON field names; TextOmitted makes
// an omitted body explicit, never a silent truncation.
type LogItem struct {
	Event
	Summary     string          `json:"summary,omitempty"`
	TextOmitted bool            `json:"text_omitted,omitempty"`
	Origin      *LogOrigin      `json:"origin,omitempty"`
	Attachments []LogAttachment `json:"attachments,omitempty"`
}

// LogPage is one stable index page. Complete false with Incomplete gaps
// means the scope was not fully scanned; unscanned data is never shown
// as a complete result.
type LogPage struct {
	Events     []LogItem   `json:"events"`
	NextCursor string      `json:"next_cursor,omitempty"`
	Coverage   LogCoverage `json:"coverage"`
	Complete   bool        `json:"complete"`
	Incomplete []LogGap    `json:"incomplete,omitempty"`
}

// LogOriginalRef identifies one event for expansion or one published
// digest for verified download.
type LogOriginalRef struct {
	Project string `json:"project"`
	Issue   string `json:"issue"`
	ID      string `json:"id,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Path    string `json:"path,omitempty"`
}

// LogJournal is the additive, read-only projection of one journal
// summary event's bounded body (#642). It carries the summary's
// associations and explicit gaps verbatim, never inferred, and resolves
// every file in its Files list against the log index and the issue's
// published original store. An empty Kind names a CLI launch; a producer
// kind names shared evidence (lifecycle, message, tool, check, scene).
//
// A file's Status is "online" only when the issue's log index carries an
// original event for the digest and the published manifest and every
// segment are present and regular; "missing" when either is absent and
// "corrupt" when the manifest or an entry is invalid. DownloadURL is set
// only for an online original, so a missing or damaged original is an
// explicit state
// rather than a broken link. Interruption is read from the structured
// Outcome ("interrupted") and Gaps, never from prose in a diagnostic.
type LogJournal struct {
	Version    int              `json:"version,omitempty"`
	Kind       string           `json:"kind,omitempty"`
	Session    string           `json:"session,omitempty"`
	Member     string           `json:"member,omitempty"`
	Role       string           `json:"role,omitempty"`
	Delegation int              `json:"delegation,omitempty"`
	Instance   string           `json:"instance,omitempty"`
	Launch     int              `json:"launch,omitempty"`
	Attempt    int              `json:"attempt,omitempty"`
	CLI        string           `json:"cli,omitempty"`
	Model      string           `json:"model,omitempty"`
	ArgvKey    string           `json:"argv_key,omitempty"`
	StartedAt  string           `json:"started_at,omitempty"`
	EndedAt    string           `json:"ended_at,omitempty"`
	Outcome    string           `json:"outcome,omitempty"`
	Cause      string           `json:"cause,omitempty"`
	Gaps       []string         `json:"gaps,omitempty"`
	Files      []LogJournalFile `json:"files,omitempty"`
}

// LogJournalFile is one file a journal summary lists, with the resolved
// availability of its content-addressed original.
type LogJournalFile struct {
	Rel         string `json:"rel"`
	Digest      string `json:"digest"`
	Size        int64  `json:"size,omitempty"`
	Status      string `json:"status"` // online, missing or corrupt
	DownloadURL string `json:"download_url,omitempty"`
}

// LogOriginal is one expanded event: the full authoritative body, where
// it came from, and the published attachments it directly references.
// Journal is the additive structured projection of a journal summary
// event (nil for every other kind and for list rows).
type LogOriginal struct {
	Event       Event           `json:"event"`
	Origin      LogOrigin       `json:"origin"`
	Attachments []LogAttachment `json:"attachments,omitempty"`
	Journal     *LogJournal     `json:"journal,omitempty"`
}

// LogOriginalStream is one fully verified original ready to stream.
type LogOriginalStream struct {
	Ref  LogOriginalRef
	Size int64
	Body io.ReadCloser
}

// LogIndexStatus reports the index generation and coverage the Server
// can serve, or why it cannot.
type LogIndexStatus struct {
	State      string    `json:"state"` // ready, building, missing, corrupt, stale or disabled
	Snapshot   string    `json:"snapshot,omitempty"`
	Through    time.Time `json:"through,omitzero"`
	Diagnostic string    `json:"diagnostic,omitempty"`
}

// LogManifestEvent is one selected event's manifest entry.
type LogManifestEvent struct {
	ID           string          `json:"id"`
	Project      string          `json:"project,omitempty"`
	Issue        string          `json:"issue,omitempty"`
	Time         string          `json:"time,omitempty"`
	Kind         string          `json:"kind"`
	Agent        string          `json:"agent,omitempty"`
	Role         string          `json:"role,omitempty"`
	ArchivePhase string          `json:"archive_phase,omitempty"`
	Origin       *LogOrigin      `json:"origin,omitempty"`
	Attachments  []LogAttachment `json:"attachments,omitempty"`
}

// LogManifestOriginal is one deduplicated published original referenced
// by the selected events, keyed by its content digest.
type LogManifestOriginal struct {
	Digest      string   `json:"digest"`
	Kind        string   `json:"kind,omitempty"`
	Path        string   `json:"path,omitempty"`
	Project     string   `json:"project,omitempty"`
	Issue       string   `json:"issue,omitempty"`
	Size        int64    `json:"size,omitempty"`
	DownloadURL string   `json:"download_url,omitempty"`
	EventIDs    []string `json:"event_ids,omitempty"`
}

// LogExport is the exact selection/order of one index export: the full
// events (expanded from authoritative originals on demand), coverage,
// completeness and deduplicated published originals.
type LogExport struct {
	Events     []Event               `json:"-"`
	NextCursor string                `json:"next_cursor,omitempty"`
	Coverage   LogCoverage           `json:"coverage"`
	Complete   bool                  `json:"complete"`
	Incomplete []LogGap              `json:"incomplete,omitempty"`
	Originals  []LogManifestOriginal `json:"originals,omitempty"`
}

// LogExportManifest describes one export selection, its coverage and
// completeness, its events and the deduplicated originals they
// reference. Coverage is nil for the legacy full-body export path,
// which has no index snapshot.
type LogExportManifest struct {
	Coverage   *LogCoverage          `json:"coverage,omitempty"`
	Complete   bool                  `json:"complete"`
	Incomplete []LogGap              `json:"incomplete,omitempty"`
	Events     []LogManifestEvent    `json:"events"`
	Originals  []LogManifestOriginal `json:"originals,omitempty"`
}

// The optional Server capabilities the connector uses when present.
// Older Desk implementations keep working through the legacy
// LogsQuery method: no method below is required by Desk.
type LogReader interface {
	LogsPage(context.Context, LogQuery) (LogPage, error)
	LocateLogOriginal(context.Context, LogOriginalRef) (LogOriginal, error)
}

type LogSearcher interface {
	SearchLogs(context.Context, LogQuery) (LogPage, error)
}

type LogExporter interface {
	ExportLogs(context.Context, LogQuery) (LogExport, error)
	ExportManifest(context.Context, LogQuery) (LogExportManifest, error)
}

type LogIndexer interface {
	RebuildLogIndex(context.Context) (LogIndexStatus, error)
	LogIndexStatus(context.Context) LogIndexStatus
}

type LogOriginalOpener interface {
	OpenLogOriginal(context.Context, LogOriginalRef) (LogOriginalStream, error)
}

// LogArtifactURL is the authenticated download entry for one published
// digest in one issue scope.
func LogArtifactURL(project, issue, digest string) string {
	v := url.Values{}
	v.Set("project", project)
	v.Set("issue", issue)
	v.Set("digest", digest)
	return "/api/logs/artifact?" + v.Encode()
}

func logAttachmentOf(e Event) (LogAttachment, bool) {
	if (e.Kind != "artifact" && e.Kind != OriginalKind) || e.To == "" || !ArtifactDigest(e.To) {
		return LogAttachment{}, false
	}
	return LogAttachment{
		Digest:      e.To,
		Kind:        e.Kind,
		Path:        e.Text,
		Status:      e.ArtifactStatus,
		Pinned:      e.ArtifactPinned,
		DownloadURL: LogArtifactURL(e.Project, e.Issue, e.To),
	}, true
}

func addManifestOriginal(m *LogExportManifest, idx map[string]int, a LogAttachment, eventID, project, issue string) {
	if a.Digest == "" {
		return
	}
	if i, ok := idx[a.Digest]; ok {
		if eventID != "" && !slices.Contains(m.Originals[i].EventIDs, eventID) {
			m.Originals[i].EventIDs = append(m.Originals[i].EventIDs, eventID)
		}
		return
	}
	idx[a.Digest] = len(m.Originals)
	entry := LogManifestOriginal{
		Digest: a.Digest, Kind: a.Kind, Path: a.Path, Project: project, Issue: issue,
		Size: a.Size, DownloadURL: a.DownloadURL,
	}
	if eventID != "" {
		entry.EventIDs = []string{eventID}
	}
	m.Originals = append(m.Originals, entry)
}

// LogManifestFromPage builds the manifest for exactly the page's event
// selection, deduplicating referenced originals by content digest.
func LogManifestFromPage(page LogPage) LogExportManifest {
	m := LogExportManifest{
		Coverage:   &page.Coverage,
		Complete:   page.Complete,
		Incomplete: page.Incomplete,
		Events:     make([]LogManifestEvent, 0, len(page.Events)),
	}
	orig := map[string]int{}
	for _, it := range page.Events {
		e := it.Event
		m.Events = append(m.Events, LogManifestEvent{
			ID: e.ID, Project: e.Project, Issue: e.Issue, Time: e.Time, Kind: e.Kind,
			Agent: e.Agent, Role: e.Role, ArchivePhase: e.ArchivePhase,
			Origin: it.Origin, Attachments: it.Attachments,
		})
		for _, a := range it.Attachments {
			addManifestOriginal(&m, orig, a, e.ID, e.Project, e.Issue)
		}
		if it.Origin != nil && it.Origin.Digest != "" &&
			(it.Origin.Storage == "artifact" || it.Origin.Storage == "original") {
			attr, ok := logAttachmentOf(e)
			if !ok {
				attr = LogAttachment{
					Digest: it.Origin.Digest, Kind: e.Kind, Path: it.Origin.Path,
					Size: it.Origin.Size, DownloadURL: it.Origin.DownloadURL,
				}
			}
			addManifestOriginal(&m, orig, attr, e.ID, e.Project, e.Issue)
		}
	}
	return m
}

// LogManifestFromEvents builds the manifest for the legacy full-body
// read, which carries no index coverage snapshot.
func LogManifestFromEvents(events []Event) LogExportManifest {
	page := LogPage{Events: make([]LogItem, 0, len(events)), Complete: true}
	for _, e := range events {
		item := LogItem{Event: e}
		if a, ok := logAttachmentOf(e); ok {
			item.Attachments = []LogAttachment{a}
		}
		page.Events = append(page.Events, item)
	}
	m := LogManifestFromPage(page)
	m.Coverage = nil
	return m
}

// LogManifestFromExport builds the manifest for one exported selection.
// The export's own deduplicated originals are authoritative; when it
// carries none, they are derived from the events' direct attachments.
func LogManifestFromExport(res LogExport) LogExportManifest {
	m := LogExportManifest{
		Coverage:   &res.Coverage,
		Complete:   res.Complete,
		Incomplete: res.Incomplete,
		Events:     make([]LogManifestEvent, 0, len(res.Events)),
		Originals:  append([]LogManifestOriginal(nil), res.Originals...),
	}
	orig := map[string]int{}
	for i, o := range m.Originals {
		orig[o.Digest] = i
	}
	for _, e := range res.Events {
		me := LogManifestEvent{
			ID: e.ID, Project: e.Project, Issue: e.Issue, Time: e.Time, Kind: e.Kind,
			Agent: e.Agent, Role: e.Role, ArchivePhase: e.ArchivePhase,
		}
		if a, ok := logAttachmentOf(e); ok {
			me.Attachments = []LogAttachment{a}
			if len(res.Originals) == 0 {
				addManifestOriginal(&m, orig, a, e.ID, e.Project, e.Issue)
			}
		}
		m.Events = append(m.Events, me)
	}
	return m
}
