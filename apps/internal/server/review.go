package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordRound persists one formal review conclusion the current claim made
// while its run continues. The Server checks that the claim is still the
// valid one, that the record is complete and well-formed, that it binds the
// exact candidate and baseline it judged and a version this execution could
// actually have seen — the claimed one or the platform's current one, which
// the Team adopts after a mid-run edit — and that it is the next consecutive
// round of the recorded history, so no team can write out of order, leave a
// gap or rewrite what earlier reviewers concluded. The claim-time snapshot
// (the rounds the claim received in its job) is the boundary: a round the
// snapshot already holds belongs to an earlier execution and is never
// accepted again, not even byte for byte. An approval is validated against
// the same finding replay the Team uses: an open blocker or evidence gap the
// record does not resolve or overturn — with this round's basis — refuses
// the record. An approval naming an archived object is a partial pass: it
// records without a Git candidate and never gates on the candidate's open
// findings, and delivery refuses it outright. The record is context for
// independent judgment, never an authorization: delivery keeps verifying
// the exact candidate, version and approval.
//
// History is append-only: a round recorded again under the same number is
// accepted only when it is this claim byte-for-byte re-submitting the tail
// it recorded — the retry path for an ambiguous write — and a different
// record under a recorded round is a refused rewrite, so no team — not even
// a stale one that still holds a valid-looking claim — can rewrite what
// earlier reviewers concluded or re-own another claim's round.
func (s *Server) recordRound(ctx context.Context, key string, r p.Review) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Object == "" && (r.Head == "" || r.Base == "") {
		return errors.New("a review record binds the exact candidate and baseline it judged")
	}
	fresh, err := s.hosts[j.Project.Name].Get(ctx, j.Issue.ID)
	if err != nil {
		return err
	}
	if r.Digest != j.Digest && r.Digest != digest(fresh) {
		return errors.New("the review record binds neither the claimed issue version nor the platform's current one; check the version this round actually judged")
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	// The claimed rounds are the claim-time snapshot: every round at or
	// before it belongs to an earlier execution. Replaying one — under the
	// old number, verbatim or not — can never become this claim's record.
	for i := range d.Rounds {
		prev := d.Rounds[i]
		if prev.Round != r.Round {
			continue
		}
		if i == len(d.Rounds)-1 && r.Round > len(j.Rounds) && sameReview(prev, r) {
			// This claim re-submitting the exact tail it recorded is an
			// idempotent duplicate: the retry path for an ambiguous write.
			return nil
		}
		return fmt.Errorf("review round %d is already recorded; history cannot be rewritten or replayed", r.Round)
	}
	if r.Round != len(d.Rounds)+1 {
		return fmt.Errorf("review round %d is out of order: the next recorded round must be %d", r.Round, len(d.Rounds)+1)
	}
	if err := findingRefs(d.Rounds, r.Findings); err != nil {
		return err
	}
	if r.Object != "" {
		// A non-code object binds the bytes actually archived this task: the
		// stated digest must name content in this claim's artifact archive
		// and hash to it. A fabricated, foreign or corrupted digest is a
		// diagnosable refusal — nothing enters the history.
		if err := verifyArchivedObject(j.ArtifactDir, r.Object, r.ObjectDigest); err != nil {
			return err
		}
	}
	if r.Decision == "approve" && r.Object == "" {
		if open := p.UnresolvedFindings(d.Rounds, r.Findings); len(open) > 0 {
			return fmt.Errorf("approval over unresolved findings %s: state each one's fate — resolved or overturned with this round's basis", p.FormatFindings(open))
		}
	}
	d.Rounds = append(d.Rounds, r)
	return d.save(ctx, j.Project, j.Issue.ID)
}

func sameReview(a, b p.Review) bool { return reflect.DeepEqual(a, b) }

// findingRefs checks the record's finding entries against the recorded
// history: every finding in a persisted record carries its tracker ID (the
// program assigns new ids, so nothing enters the replay untracked), a
// reference must name a finding the history tracks, a known finding cannot
// restate the severity it was first recorded with, and a brand-new finding
// enters open — a resolution is a judgment over something already recorded —
// carrying exactly the tracker ID the program would assign next, so no
// hand-written ID can enter the tracker out of order or close a finding
// nobody recorded. The reviewer's own handoff is stricter still: there a
// new finding never carries an ID; the program assigns it.
func findingRefs(rounds []p.Review, stated []p.Finding) error {
	for i := range stated {
		if stated[i].ID == "" {
			return fmt.Errorf("finding %d: every finding in a recorded round carries its tracker ID; the program assigns new ids", i+1)
		}
	}
	tracked := p.ReplayFindings(rounds)
	hist := rounds
	for _, f := range stated {
		prev, ok := tracked[f.ID]
		if ok {
			if prev.Severity != f.Severity {
				return fmt.Errorf("finding %q stays %s: a restatement cannot change the severity it was recorded with", f.ID, prev.Severity)
			}
			continue
		}
		if f.Status == p.StatusResolved || f.Status == p.StatusOverturned {
			return fmt.Errorf("finding %q is new to the tracker and cannot arrive %s; record it open first", f.ID, f.Status)
		}
		next := p.NextFindingID(hist)
		if f.ID != next {
			return fmt.Errorf("unknown finding %q: judge the ids the recorded history holds, or take the next tracker id %s for a new finding", f.ID, next)
		}
		hist = append(hist, p.Review{Findings: []p.Finding{f}})
	}
	return nil
}

// appendRound adds a delivered review to the issue's history. Only a
// verified legacy result — an unnumbered review in the genuine old format —
// is inserted here, numbered after the recorded rounds: deliveredRound has
// already refused everything that is not a genuine legacy record, so the
// number is simply the next one. A structured round was recorded while the
// run was live and is never appended twice.
func appendRound(rounds []p.Review, r p.Review) []p.Review {
	if r.Round != 0 {
		return rounds
	}
	r.Round = len(rounds) + 1
	return append(rounds, r)
}

// deliveredRound verifies a ready result's review against the history
// recorded before delivery. snap is the size of the recorded history this
// claim received at claim time — the boundary between earlier executions'
// conclusions and this claim's own records. A structured round must be one
// this claim recorded — strictly newer than the snapshot — and exactly the
// latest one persisted: an approval a later recorded round superseded, a
// rewritten round, a never-recorded round and an older claim's replayed
// approval all refuse, so only the conclusion this claim actually persisted
// can publish. An approval naming a non-code object is a partial pass and
// never publishes the candidate. A legacy result carries no round and no
// structured field — the genuine old format only: anything else stripped of
// its number is refused, as is a legacy approval from a claim that already
// recorded structured rounds. Legacy keeps the older delivery semantics —
// the Server numbers it at delivery — but it can never answer the structured
// history: while a recorded blocker or evidence gap is still open, an
// unnumbered approval must not publish.
func deliveredRound(d *decision, snap int, r p.Result) error {
	v := r.Review
	if v.Object != "" {
		return errors.New("submission: a partial approval of a non-code object never publishes the candidate; review the candidate itself and deliver that approval")
	}
	if v.Round > 0 {
		if v.Round <= snap {
			return fmt.Errorf("submission: review round %d is part of the history this claim received; a round from the claim-time snapshot is never this claim's own conclusion", v.Round)
		}
		var prev *p.Review
		for i := range d.Rounds {
			if d.Rounds[i].Round == v.Round {
				prev = &d.Rounds[i]
				break
			}
		}
		if prev == nil {
			return fmt.Errorf("submission: review round %d was never recorded under this claim; record the conclusion through the review entry before delivering", v.Round)
		}
		if !sameReview(*prev, v) {
			return errors.New("submission: the delivered review differs from the recorded round with the same number; history cannot be rewritten")
		}
		if last := d.Rounds[len(d.Rounds)-1]; last.Round != prev.Round {
			return fmt.Errorf("submission: review round %d is superseded by recorded round %d; the latest recorded conclusion is the one that publishes", prev.Round, last.Round)
		}
		return nil
	}
	if !legacyReview(v) {
		return errors.New("submission: an unnumbered review with structured fields is not a legacy record; deliver the recorded round instead")
	}
	for i := range d.Rounds {
		if d.Rounds[i].Round > snap {
			return errors.New("submission: this claim already recorded structured review rounds; deliver the recorded round instead of an unnumbered legacy approval")
		}
	}
	if v.Decision != "approve" {
		return nil
	}
	if open := p.UnresolvedFindings(d.Rounds, nil); len(open) > 0 {
		return fmt.Errorf("submission: the recorded history still holds unresolved findings %s; a review bound to a recorded round must resolve or overturn each one before the candidate publishes", p.FormatFindings(open))
	}
	return nil
}

// verifyArchivedObject confirms a record's non-code object binds content
// this task actually archived: the digest must be a 64-character lowercase
// SHA-256 naming a file in this claim's artifact archive, and the archived
// content must hash back to it. A fabricated digest, content from another
// task's archive and a corrupted entry all refuse with a diagnosable error,
// and the record never enters the history.
func verifyArchivedObject(dir, name, digest string) error {
	if len(digest) != 64 {
		return fmt.Errorf("object %s: digest %q is not a 64-character SHA-256 content digest", name, digest)
	}
	if _, err := hex.DecodeString(digest); err != nil || digest != strings.ToLower(digest) {
		return fmt.Errorf("object %s: digest %q is not lowercase hex", name, digest)
	}
	f, err := os.OpenInRoot(dir, digest)
	if err != nil {
		return fmt.Errorf("object %s: no archived content %s in this task's artifact archive; a review object binds content a member published through CV_ARTIFACT_DIR, never a stated digest", name, digest)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("object %s: archived %s is not a regular content file", name, digest)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("object %s: read archived %s: %v", name, digest, err)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != digest {
		return fmt.Errorf("object %s: archived %s hashes to %s; the archive entry is corrupt or was replaced", name, digest, got)
	}
	return nil
}

// legacyReview reports whether an unnumbered review is the genuine old
// format: round zero — never a negative number — and no structured field
// set, a Member binding included. A modern record missing only its round
// number is not legacy and must deliver through its recorded round.
func legacyReview(v p.Review) bool {
	return v.Round == 0 && v.Member == "" && v.Reviewer == "" && v.Guidance == "" &&
		v.Scope == "" && v.Acceptance == "" && v.Evidence == "" && v.Architecture == "" &&
		v.Object == "" && v.ObjectDigest == "" && len(v.Findings) == 0
}

// reviewLog serves the issue's recorded review history to the console's
// authenticated reader: every formal conclusion with its round, reviewer,
// guidance version, scope, findings and evidence — the same records the
// teams' prompts render, queried read-only under the /api/logs/* path.
// It needs no execution claim, and no Team tool or public comment channel
// exposes it.
func (s *Server) reviewLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, issue := q.Get("project"), q.Get("issue")
	s.mu.Lock()
	pr, ok := s.projects[project]
	s.mu.Unlock()
	if !ok || issue == "" {
		http.NotFound(w, r)
		return
	}
	d, err := readDecision(r.Context(), pr, issue)
	if err != nil {
		http.Error(w, Safe(err), http.StatusUnprocessableEntity)
		return
	}
	if d.Rounds == nil {
		d.Rounds = []p.Review{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(d.Rounds)
}
