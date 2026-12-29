package team

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// archiveReferenceDigest is the content digest the artifact store returns
// for one archived body.
func archiveReferenceDigest(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

// artifactEvent returns the archived publication event for one exact
// slash-relative reference.
func artifactEvent(s *recSink, name string) (p.Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.Kind == "artifact" && e.Text == name {
			return e, true
		}
	}
	return p.Event{}, false
}

// TestArchiveReferencePublicationToInvitationAndConclusion is the normal
// entry regression for #1063: a member publishes a nested report through
// CV_ARTIFACT_DIR, its archive event carries the exact slash-relative
// reference and digest, cv_review opens the invitation with that reference
// directly, and the invited reviewer's conclusion binds the same verified
// digest without the reviewer restating the object.
func TestArchiveReferencePublicationToInvitationAndConclusion(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/archive-reference-normal"
	j.Digest = "archive-reference-normal-digest"
	report := "round 2 sharing verification\n"
	const reference = "acceptance/issue-785-sharing-round2-verification.md"
	wantDigest := archiveReferenceDigest(report)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"sharing","task":"publish the round 2 verification report"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + reference + `","reviewers":[{"id":"arch"}],"summary":"review the sharing round 2 verification"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"verification reviewed"}}`,
	})
	worker := fakeModelIn(t, bin, "sharing", `mkdir -p "$CV_ARTIFACT_DIR/acceptance" && printf '%s\n' "round 2 sharing verification" > "$CV_ARTIFACT_DIR/acceptance/issue-785-sharing-round2-verification.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"published the verification report"}}`,
	})
	review := fakeModelIn(t, bin, "arch", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"the archived verification holds"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	sink.artifactRoot = t.TempDir()
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "no_changes" {
		t.Fatalf("reviewed object task should complete without publishing: %+v %v", r, sink.kinds())
	}
	ev, ok := artifactEvent(sink, reference)
	if !ok || ev.To != wantDigest {
		t.Fatalf("archive publication metadata missing for %q: %+v %v", reference, ev, sink.kinds())
	}
	archived, err := os.ReadFile(filepath.Join(sink.artifactRoot, wantDigest))
	if err != nil || string(archived) != report {
		t.Fatalf("archived content = %q, %v; want %q", archived, err, report)
	}
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("want one invitation and one conclusion, got %+v", rec)
	}
	inv, concl := rec[0], rec[1]
	if inv.Decision != p.DecisionInvite || inv.Object != reference || inv.ObjectDigest != wantDigest || inv.Head != "" || len(inv.Assignments) != 1 || inv.Assignments[0].Member != "arch" {
		t.Fatalf("invitation does not bind the published archive reference and digest: %+v", inv)
	}
	if concl.Decision != "approve" || concl.Invite != inv.Round || concl.Object != reference || concl.ObjectDigest != wantDigest || concl.Member != "arch" || concl.Head != "" {
		t.Fatalf("conclusion does not bind the same invitation and archived content: %+v", concl)
	}
	if n := modelTurns(&sink.memSink, "arch"); n != 1 {
		t.Fatalf("the invited reviewer must run once, got %d turns", n)
	}
	if len(sink.comments) != 0 || sink.hasEvent("asked", "") || sink.hasEvent("failure", "") {
		t.Fatalf("successful archive review must need no human notification or failure: comments=%v kinds=%v", sink.comments, sink.kinds())
	}
}

// TestArchiveReferenceExtraMemberPrefixCorrected covers ticket 785: the
// Lead first refers to the report with an extra member-name prefix. The
// refusal returns at the cv_review tool boundary, before any invitation or
// review record, and the Lead corrects the reference in the same task; the
// corrected review records exactly one invitation and one conclusion over
// the archived content, with no duplicate record or human notification.
func TestArchiveReferenceExtraMemberPrefixCorrected(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/archive-reference-prefix"
	j.Digest = "archive-reference-prefix-digest"
	const reference = "acceptance/issue-785-sharing-round2-verification.md"
	const wrong = "sharing/" + reference
	wantDigest := archiveReferenceDigest("round 2 sharing verification\n")
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"sharing","task":"publish the round 2 verification report"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + wrong + `","reviewers":[{"id":"arch"}],"summary":"wrongly prefixed reference"}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + reference + `","reviewers":[{"id":"arch"}],"summary":"corrected archive reference"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"verification reviewed after correcting the reference"}}`,
	})
	worker := fakeModelIn(t, bin, "sharing", `mkdir -p "$CV_ARTIFACT_DIR/acceptance" && printf '%s\n' "round 2 sharing verification" > "$CV_ARTIFACT_DIR/acceptance/issue-785-sharing-round2-verification.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"published the verification report"}}`,
	})
	review := fakeModelIn(t, bin, "arch", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"the archived verification holds"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	sink.artifactRoot = t.TempDir()
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "no_changes" {
		t.Fatalf("corrected archive review should complete without publishing: %+v", r)
	}
	if !sink.hasEvent("tool_error", wrong) || !sink.hasEvent("tool_error", "not in the shared archive") {
		t.Fatalf("the extra-prefix reference must return an actionable tool error: %v", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("wrong reference must leave no invitation or duplicate record: %+v", rec)
	}
	if rec[0].Decision != p.DecisionInvite || rec[0].Object != reference || rec[0].ObjectDigest != wantDigest {
		t.Fatalf("the corrected invitation binds the exact archive reference and digest: %+v", rec[0])
	}
	if rec[1].Object != reference || rec[1].ObjectDigest != wantDigest || rec[1].Invite != rec[0].Round || rec[1].Decision != "approve" {
		t.Fatalf("the corrected conclusion binds the same content and invitation: %+v", rec[1])
	}
	if n := modelTurns(&sink.memSink, "arch"); n != 1 {
		t.Fatalf("the rejected reference must not start the reviewer: %d turns", n)
	}
	if len(sink.comments) != 0 || sink.hasEvent("asked", "") || sink.hasEvent("failure", "") {
		t.Fatalf("corrected reference must need no human intervention or run failure: comments=%v kinds=%v", sink.comments, sink.kinds())
	}
}

// TestArchiveReferenceMissingCorrected covers a truly missing path: the
// refusal reaches the Lead at the cv_review entry before any invitation or
// record, names the missing archive cause, and the corrected reference
// completes the review once.
func TestArchiveReferenceMissingCorrected(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/archive-reference-missing"
	j.Digest = "archive-reference-missing-digest"
	const missing = "acceptance/does-not-exist.md"
	const reference = "acceptance/named.md"
	wantDigest := archiveReferenceDigest("named report\n")
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"sharing","task":"publish the named report"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + missing + `","reviewers":[{"id":"arch"}],"summary":"missing reference"}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + reference + `","reviewers":[{"id":"arch"}],"summary":"corrected reference"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"reviewed the named report"}}`,
	})
	worker := fakeModelIn(t, bin, "sharing", `mkdir -p "$CV_ARTIFACT_DIR/acceptance" && printf '%s\n' "named report" > "$CV_ARTIFACT_DIR/acceptance/named.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"published the report"}}`,
	})
	review := fakeModelIn(t, bin, "arch", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"the named report holds"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	sink.artifactRoot = t.TempDir()
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "no_changes" {
		t.Fatalf("corrected archive review should complete without publishing: %+v", r)
	}
	if !sink.hasEvent("tool_error", missing) || !sink.hasEvent("tool_error", "not in the shared archive") {
		t.Fatalf("missing archive reference must be refused as missing: %v", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("a missing reference must leave no invitation or record: %+v", rec)
	}
	if rec[0].Decision != p.DecisionInvite || rec[0].Object != reference || rec[0].ObjectDigest != wantDigest {
		t.Fatalf("corrected invitation must bind the report digest: %+v", rec[0])
	}
	if rec[1].Object != reference || rec[1].ObjectDigest != wantDigest || rec[1].Invite != rec[0].Round {
		t.Fatalf("corrected conclusion must bind the same content: %+v", rec[1])
	}
	if n := modelTurns(&sink.memSink, "arch"); n != 1 {
		t.Fatalf("a missing reference must start no reviewer: %d turns", n)
	}
	if len(sink.comments) != 0 || sink.hasEvent("asked", "") || sink.hasEvent("failure", "") {
		t.Fatalf("a missing reference must need no human notification or run failure: comments=%v kinds=%v", sink.comments, sink.kinds())
	}
}

// TestArchiveReferenceConflictCorrected publishes one archive name with two
// different contents from two members. The refusal names the conflicting
// members and records nothing; correcting to a uniquely published name
// completes the review once with the verified digest.
func TestArchiveReferenceConflictCorrected(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/archive-reference-conflict"
	j.Digest = "archive-reference-conflict-digest"
	const conflicting = "acceptance/report.md"
	const unique = "acceptance/named.md"
	wantDigest := archiveReferenceDigest("named report\n")
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"sharing","task":"publish the shared report and a uniquely named one"},{"id":"other","task":"publish another report with the same name"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + conflicting + `","reviewers":[{"id":"arch"}],"summary":"conflicting reference"}}`,
		`{"name":"cv_review","arguments":{"integrate":[],"object":"` + unique + `","reviewers":[{"id":"arch"}],"summary":"corrected unique reference"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"reviewed the uniquely named report"}}`,
	})
	// One script serves both concurrent workers and derives its publication
	// from the private CV_ARTIFACT_DIR name, so each publishes its own report.
	publishScript := filepath.Join(bin, "publisher")
	if err := os.WriteFile(publishScript, []byte(`#!/bin/sh
id=$(basename "$CV_ARTIFACT_DIR")
mkdir -p "$CV_ARTIFACT_DIR/acceptance"
printf '%s\n' "$id report" > "$CV_ARTIFACT_DIR/acceptance/report.md"
if [ "$id" = sharing ]; then printf '%s\n' "named report" > "$CV_ARTIFACT_DIR/acceptance/named.md"; fi
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"published the report"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'Completed the tool request'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	review := fakeModelIn(t, bin, "arch", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"the named report holds"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	sink.artifactRoot = t.TempDir()
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: []string{publishScript}, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "no_changes" {
		t.Fatalf("corrected unique archive review should complete without publishing: %+v", r)
	}
	if !sink.hasEvent("tool_error", "matches several archived contents") {
		t.Fatalf("conflicting archive reference must name the conflict: %v", sink.kinds())
	}
	sink.mu.Lock()
	events := append([]p.Event(nil), sink.events...)
	sink.mu.Unlock()
	foundConflict := false
	for _, e := range events {
		if e.Kind == "tool_error" && e.To == "cv_review" && strings.Contains(e.Text, conflicting) && e.Agent == "lead" {
			foundConflict = true
			if !strings.Contains(e.Text, "sharing") || !strings.Contains(e.Text, "other") {
				t.Fatalf("conflict diagnosis must identify the conflicting members: %s", e.Text)
			}
		}
	}
	if !foundConflict {
		t.Fatalf("conflict refusal must reach the Lead at cv_review: %v", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("a conflicting reference must leave no invitation or record: %+v", rec)
	}
	if rec[0].Decision != p.DecisionInvite || rec[0].Object != unique || rec[0].ObjectDigest != wantDigest {
		t.Fatalf("corrected invitation must bind the unique report digest: %+v", rec[0])
	}
	if rec[1].Object != unique || rec[1].ObjectDigest != wantDigest || rec[1].Invite != rec[0].Round {
		t.Fatalf("corrected conclusion must bind the same unique content: %+v", rec[1])
	}
	if n := modelTurns(&sink.memSink, "arch"); n != 1 {
		t.Fatalf("a conflicting reference must start no reviewer: %d turns", n)
	}
	if len(sink.comments) != 0 || sink.hasEvent("asked", "") || sink.hasEvent("failure", "") {
		t.Fatalf("a conflicting reference must need no human notification or run failure: comments=%v kinds=%v", sink.comments, sink.kinds())
	}
}

// TestReviewObjectInputRefusesBeforeHandoff proves the Lead's cv_review tool
// returns correctable archive-reference errors without recording a handoff,
// so the same session can restate the corrected call once. It covers an
// extra member prefix, a missing name and a malformed relative path.
func TestReviewObjectInputRefusesBeforeHandoff(t *testing.T) {
	const reference = "acceptance/report.md"
	lead := &member{id: "lead", role: "lead"}
	sink := &memSink{}
	tm := &team{
		dir:   t.TempDir(),
		job:   baseJob("repo"),
		sink:  sink,
		wake:  make(chan struct{}, 1),
		inbox: map[string][]msg{},
		members: map[string]*member{
			"lead":    lead,
			"sharing": {id: "sharing", role: "worker", archived: map[string]string{reference: "digest-a"}},
		},
	}
	sess := newSession(t.Context(), tm, lead, false)
	for i, tc := range []struct{ object, want string }{
		{"sharing/" + reference, "not in the shared archive"},
		{"acceptance/missing.md", "not in the shared archive"},
		{"../escape.md", "not a valid shared archive reference"},
	} {
		args := fmt.Sprintf(`{"integrate":[],"object":%q,"reviewers":[{"id":"arch"}],"summary":"bad reference"}`, tc.object)
		if _, err := sess.invoke("cv_review", []byte(args)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("case %d (%s): want %q, got %v", i, tc.object, tc.want, err)
		}
		if sess.next.Action != "" {
			t.Fatalf("case %d recorded a handoff before the reference was valid: %+v", i, sess.next)
		}
		if len(tm.rounds) != 0 || len(sink.reviewRounds) != 0 {
			t.Fatalf("case %d mutated review history: rounds=%+v records=%+v", i, tm.rounds, sink.reviewRounds)
		}
	}
	args := fmt.Sprintf(`{"integrate":[],"object":%q,"reviewers":[{"id":"arch"}],"summary":"corrected reference"}`, reference)
	if _, err := sess.invoke("cv_review", []byte(args)); err != nil {
		t.Fatalf("corrected reference must be accepted: %v", err)
	}
	if sess.next.Action != "review" || sess.next.Object != reference {
		t.Fatalf("corrected handoff must carry the exact archive reference: %+v", sess.next)
	}
	if sink.hasEvent("failure", "") || sink.hasEvent("asked", "") {
		t.Fatalf("reference correction must need no failure or human notification: %v", sink.kinds())
	}
}

// TestReviewerConclusionReferenceCorrectionAtToolBoundary: the reviewer's
// own formal conclusion also refuses a bad archive reference in the same
// session, before any record, and accepts the corrected whole handoff once.
func TestReviewerConclusionReferenceCorrectionAtToolBoundary(t *testing.T) {
	const reference = "acceptance/issue-785-sharing-round2-verification.md"
	const wrong = "sharing/" + reference
	digest := archiveReferenceDigest("round 2 sharing verification\n")
	rev := &member{id: "rev", role: "reviewer"}
	sess, sink := review872CallTeam(t, rev, map[string]string{reference: digest})
	// Add a conflicting member under the same name for a second refusal.
	sess.team.members["other"] = &member{id: "other", role: "worker", archived: map[string]string{
		"acceptance/report.md": "deadbeef",
	}}
	sess.team.members["rev"].archived = map[string]string{
		"acceptance/report.md": digest,
		"acceptance/unique.md": digest,
	}

	bad := sess.call("1", "cv_approve", json.RawMessage(`{"summary":"wrong prefixed reference","object":"`+wrong+`"}`))
	if !bad.IsError || !strings.Contains(bad.Content[0]["text"], "not in the shared archive") {
		t.Fatalf("wrong conclusion reference must refuse in the same session: %v", bad)
	}
	conflict := sess.call("2", "cv_approve", json.RawMessage(`{"summary":"conflicting reference","object":"acceptance/report.md"}`))
	if !conflict.IsError || !strings.Contains(conflict.Content[0]["text"], "matches several archived contents") {
		t.Fatalf("conflicting conclusion reference must name the conflict: %v", conflict)
	}
	sink.mu.Lock()
	before := append([]p.Review(nil), sink.reviewRounds...)
	sink.mu.Unlock()
	if len(before) != 0 {
		t.Fatalf("refused conclusions must record nothing: %+v", before)
	}
	ok := sess.call("3", "cv_approve", json.RawMessage(`{"summary":"corrected reference","object":"`+reference+`"}`))
	if ok.IsError {
		t.Fatalf("corrected conclusion must be accepted: %v", ok)
	}
	sink.mu.Lock()
	rec := append([]p.Review(nil), sink.reviewRounds...)
	sink.mu.Unlock()
	if len(rec) != 1 || rec[0].Object != reference || rec[0].ObjectDigest != digest || rec[0].Decision != "approve" {
		t.Fatalf("corrected conclusion must record exactly one bound record: %+v", rec)
	}
	if sink.hasEvent("failure", "") {
		t.Fatalf("reference correction must not fail the run: %v", sink.kinds())
	}
}

// TestArchiveReferencePreservesIOFailureAndSlashMetadata checks that a real
// publication I/O failure keeps its own cause and is cleared by a successful
// retry, and that the archived map key matches the slash-relative reference
// shown by the artifact event.
func TestArchiveReferencePreservesIOFailureAndSlashMetadata(t *testing.T) {
	tm := &team{
		dir:     t.TempDir(),
		sink:    &memSink{artifactErr: errors.New("upload spool unavailable"), artifactRoot: t.TempDir()},
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	m := &member{id: "sharing", role: "worker"}
	tm.members[m.id] = m
	path := filepath.Join(tm.dir, "artifacts", m.id, "acceptance", "report.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("report body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tm.archiveOutputs(t.Context(), m); err == nil || !strings.Contains(err.Error(), "upload spool unavailable") {
		t.Fatalf("publication I/O failure must keep its cause: %v", err)
	}
	if _, err := tm.resolveArtifact("acceptance/report.md"); err == nil || !strings.Contains(err.Error(), "upload spool unavailable") {
		t.Fatalf("reference resolution must preserve the real archive failure cause: %v", err)
	}
	// A real archive retry after the store recovers succeeds and clears the
	// failure; the archived reference is the slash-relative name on every OS.
	tm.sink.(*memSink).artifactErr = nil
	if err := tm.archiveOutputs(t.Context(), m); err != nil {
		t.Fatalf("archive retry: %v", err)
	}
	want := archiveReferenceDigest("report body\n")
	got, err := tm.resolveArtifact("acceptance/report.md")
	if err != nil || got != want {
		t.Fatalf("archived slash reference = %q, %v; want %q", got, err, want)
	}
	tm.mu.Lock()
	_, archived := m.archived["acceptance/report.md"]
	tm.mu.Unlock()
	if !archived {
		t.Fatalf("archived metadata key must be slash-relative: %+v", m.archived)
	}
}
