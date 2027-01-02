package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// logQuery is the server-internal normalized selection: the exact
// additive protocol fields plus Limit/Cursor/Page, so the index path
// has one authoritative interpretation shared by page/search/export.
type logQuery struct {
	Project, Issue                string
	Profile, Kind, Agent, Session string
	Since, Until                  time.Time
	Limit                         int
	Cursor                        string
	Call, Provider, Model, Result string
	PR, Candidate, Commit         string
	To, Digest, MessageID         string
	Delegation                    int
	Text                          string
	ExplicitIndex                 bool
}

func normalizeLogQuery(q p.LogQuery) logQuery {
	return logQuery{
		Project: q.Project, Issue: q.Issue, Profile: q.Profile,
		Kind: q.Kind, Agent: q.Agent, Session: q.Session,
		Since: q.Since, Until: q.Until, Limit: q.Limit, Cursor: q.Cursor,
		Call: q.Call, Provider: q.Provider, Model: q.Model, Result: q.Result,
		PR: q.PR, Candidate: q.Candidate, Commit: q.Commit,
		To: q.To, Digest: q.Digest, MessageID: q.MessageID, Delegation: q.Delegation,
		Text: q.Text, ExplicitIndex: q.UsesIndex(),
	}
}

// logSnippet bounds an event body to a display/search summary. The full
// body is never copied into the index.
func logSnippet(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	r := []rune(text)
	if len(r) <= logSnippetRunes {
		return text, false
	}
	return string(r[:logSnippetRunes]), true
}

func logBodySHA(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func logTimeNS(raw string) (int64, bool) {
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return math.MinInt64, false
	}
	return at.UnixNano(), true
}

// multiValue normalizes a set of recorded identifiers into a newline
// delimiter-safe membership column. A query value containing a newline
// can never match an identifier, so it cannot inject delimiters.
func multiValue(vals ...string) string {
	var out []string
	seen := map[string]bool{}
	for _, v := range vals {
		v = strings.ReplaceAll(strings.TrimSpace(v), "\n", " ")
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return ""
	}
	sort.Strings(out)
	return "\n" + strings.Join(out, "\n") + "\n"
}

func multiMatch(col, val string) bool {
	val = strings.ReplaceAll(strings.TrimSpace(val), "\n", " ")
	if val == "" {
		return true
	}
	return strings.Contains(col, "\n"+val+"\n")
}

// multiValuePattern builds the exact delimiter-bounded needle used both
// by SQL instr filters and Go-side multiMatch for one filter value.
func multiValuePattern(val string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(val), "\n", " ")
	if norm == "" {
		return ""
	}
	return "\n" + norm + "\n"
}

type logIndexRow struct {
	Seq         int64
	Project     string
	Issue       string
	ID          string
	Time        string
	TimeNS      int64
	TimeValid   bool
	Kind        string
	Agent       string
	Role        string
	Profile     string
	Session     string
	CallIDs     string
	Providers   string
	Models      string
	Results     string
	PRIDs       string
	Candidates  string
	Commits     string
	Meta        string // JSON of the event with Text cleared (metadata only)
	Fingerprint string
	Snippet     string
	BodyLen     int
	Truncated   bool
	BodySHA     string
	BodyKind    string // inline, segment, none
	Segment     string
	OrigDigest  string
	ArtPath     string
	Phase       string
	Reduced     bool
	Source      string // online, archive, auditlog
	SourceFile  string
	IndexedAt   string
}

type logKey struct {
	TimeNS         int64
	Project, Issue string
	ID             string
}

func (r logIndexRow) key() logKey {
	return logKey{TimeNS: r.TimeNS, Project: r.Project, Issue: r.Issue, ID: r.ID}
}

func (r logIndexRow) lessKey(k logKey) bool {
	if r.TimeNS != k.TimeNS {
		return r.TimeNS < k.TimeNS
	}
	if r.Project != k.Project {
		return r.Project < k.Project
	}
	if r.Issue != k.Issue {
		return r.Issue < k.Issue
	}
	return r.ID < k.ID
}

func logRowKey(project, issue, id string) string {
	return project + "\x00" + issue + "\x00" + id
}

// logRowFromEvent builds one metadata row from a full authoritative event.
// body may differ from event.Text only for a legacy compacted stripped
// event (empty, never guessed).
func (s *Server) logRowFromEvent(e p.Event, source, sourceFile, bodyKind, segmentFile, phase string, reduced bool) logIndexRow {
	text := e.Text
	meta := e
	meta.Text = ""
	meta.ArchivePhase = ""
	meta.ArtifactStatus = ""
	meta.ArtifactPinned = false
	mb, _ := json.Marshal(meta)
	snippet, truncated := logSnippet(text)
	ns, valid := logTimeNS(e.Time)
	profile := ""
	if e.Profile != nil {
		profile = e.Profile.ID
	}
	// Match the protocol's recorded facts only: Call/Result fall back to
	// the legacy audit request/outcome when the explicit field is absent;
	// Provider/Model/PR/Candidate are exact explicit fields; Commit matches
	// the candidate or a delivered commit.
	callIDs := multiValue(e.Call)
	if e.Call == "" && e.Audit != nil {
		callIDs = multiValue(e.Audit.RequestID)
	}
	results := multiValue(e.Result)
	if e.Result == "" && e.Audit != nil {
		results = multiValue(e.Audit.Outcome)
	}
	prIDs := multiValue(e.PR)
	origDigest, artPath := "", ""
	if isPublishedKind(e.Kind) && artifactDigest(e.To) {
		origDigest = e.To
		artPath = e.Text
	}
	return logIndexRow{
		Project: e.Project, Issue: e.Issue, ID: e.ID,
		Time: utcEventTime(e.Time), TimeNS: ns, TimeValid: valid,
		Kind: e.Kind, Agent: e.Agent, Role: e.Role,
		Profile: profile, Session: e.Session,
		CallIDs: callIDs, Providers: multiValue(e.Provider),
		Models: multiValue(e.Model), Results: results,
		PRIDs: prIDs, Candidates: multiValue(e.Candidate), Commits: multiValue(e.Commits...),
		Meta: string(mb), Fingerprint: eventFingerprint(e),
		Snippet: snippet, BodyLen: len(text), Truncated: truncated,
		BodySHA: logBodySHA(text), BodyKind: bodyKind, Segment: segmentFile,
		OrigDigest: origDigest, ArtPath: artPath,
		Phase: phase, Reduced: reduced, Source: source, SourceFile: sourceFile,
		IndexedAt: s.now().UTC().Format(time.RFC3339Nano),
	}
}

func (s *Server) projectRow(ctx context.Context, r logIndexRow, body string, truncated bool) p.Event {
	var e p.Event
	_ = json.Unmarshal([]byte(r.Meta), &e)
	e.Text = body
	e.ArchivePhase = r.Phase
	if e.Kind == "artifact" && len(e.To) == 64 && e.Project != "" && e.Issue != "" {
		e.ArtifactStatus, e.ArtifactPinned = artifactProjection(s.artifactDir(e.Project, e.Issue), e.To)
	}
	if e.Kind == p.OriginalKind && len(e.To) == 64 && e.Project != "" && e.Issue != "" {
		e.ArtifactStatus = originalStatus(s.artifactDir(e.Project, e.Issue), e.To)
	}
	return s.publicEventReferences(ctx, e)
}
