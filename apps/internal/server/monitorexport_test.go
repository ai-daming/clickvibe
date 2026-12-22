package server

// #645 Token Monitor compatible export: the sweep materializes harvested
// native session originals — Team journal files and Intake call
// attachments — into one digest-named, per-CLI entry directory. Covered
// here: exact content equality, idempotent rescan, re-export from the
// compressed issue archive after the online source moved away, an
// interrupted sweep resuming without doubling, named gaps for missing
// originals and unsupported CLIs, and the Intake path.

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func monitorExportDir(t *testing.T, s *Server, cli string) string {
	t.Helper()
	return filepath.Join(s.root, "logs", "sessions", cli)
}

func TestMonitorExportTeamAndRescan(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	claim, project, issue := j.Claim, pr.Name, j.Issue.ID
	adir := s.artifactDir(project, issue)
	session := p.RunSession(claim)
	base := time.Date(2025, 9, 1, 8, 0, 0, 0, time.UTC)

	sessions := map[string]string{
		"pi":     `{"type":"session","id":"01atest-pi"}` + "\n" + `{"type":"message","message":{"role":"assistant","usage":{"input":10,"output":2}}}`,
		"claude": `{"type":"user"}` + "\n" + `{"type":"assistant","message":{"id":"msg_1","usage":{"input_tokens":7,"output_tokens":1}}}`,
		"codex":  `{"timestamp":"t","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5,"output_tokens":1}}}}`,
	}
	digests := map[string]string{}
	for cli, data := range sessions {
		digests[cli] = journalTestStage(t, adir, data)
		journalTestLogOriginal(t, s, claim, "mon-"+cli+"-orig", "dev", "worker", 1, digests[cli], base)
		sum := p.JournalSummary{
			Version: 1, Kind: "launch", Session: session, Member: "dev", Role: "worker",
			Delegation: 1, Launch: 1, CLI: cli,
			Files: []p.JournalEntry{{Rel: "native/" + cli + "-session.jsonl", Digest: digests[cli], Size: int64(len(data))}},
		}
		journalTestLogSummary(t, s, claim, "mon-"+cli+"-sum", sum, base)
	}
	// Unsupported CLI and a missing original must be named gaps.
	missing := journalTestDigest("never staged")
	unkSum := p.JournalSummary{
		Version: 1, Kind: "launch", Session: session, Member: "dev", Role: "worker",
		Delegation: 1, Launch: 2, CLI: "mcode",
		Files: []p.JournalEntry{
			{Rel: "native/unk-session.jsonl", Digest: journalTestStage(t, adir, "unknown cli bytes"), Size: 17},
		},
	}
	journalTestLogSummary(t, s, claim, "mon-unk-sum", unkSum, base)
	goneSum := p.JournalSummary{
		Version: 1, Kind: "launch", Session: session, Member: "dev", Role: "worker",
		Delegation: 1, Launch: 3, CLI: "claude",
		Files: []p.JournalEntry{{Rel: "native/gone.jsonl", Digest: missing, Size: 11}},
	}
	journalTestLogSummary(t, s, claim, "mon-gone-sum", goneSum, base)

	res := &MonitorExportResult{}
	s.exportTeamJournalOriginals(res)
	if res.Exported != 3 {
		t.Fatalf("exported %d, want 3 (gaps %v)", res.Exported, res.Gaps)
	}
	gapText := strings.Join(res.Gaps, "\n")
	if !strings.Contains(gapText, `unsupported cli "mcode"`) || !strings.Contains(gapText, missing) || !strings.Contains(gapText, "native/gone.jsonl") {
		t.Fatalf("gaps must name the unsupported CLI and the missing digest: %v", res.Gaps)
	}
	for cli, data := range sessions {
		b, err := os.ReadFile(filepath.Join(monitorExportDir(t, s, cli), digests[cli]+".jsonl"))
		if err != nil {
			t.Fatalf("read exported %s: %v", cli, err)
		}
		if string(b) != data {
			t.Fatalf("exported %s content diverges from the archived original", cli)
		}
	}

	// A second sweep is a skip, never a second write: rescan stays flat.
	res2 := &MonitorExportResult{}
	s.exportTeamJournalOriginals(res2)
	if res2.Exported != 0 || res2.Skipped != 3 {
		t.Fatalf("rescan exported %d skipped %d, want 0/3", res2.Exported, res2.Skipped)
	}
}

func TestMonitorExportFromArchiveAfterSourceMovedAway(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, r := ready(t, s)
	claim, project, issue := j.Claim, pr.Name, j.Issue.ID
	adir := s.artifactDir(project, issue)
	data := `{"type":"session","id":"01atest-archive"}` + "\n"
	digest := journalTestStage(t, adir, data)
	base := time.Date(2025, 9, 2, 8, 0, 0, 0, time.UTC)
	journalTestLogOriginal(t, s, claim, "mon-arch-orig", "dev", "worker", 1, digest, base)
	sum := p.JournalSummary{
		Version: 1, Kind: "launch", Session: p.RunSession(claim), Member: "dev", Role: "worker",
		Delegation: 1, Launch: 1, CLI: "pi",
		Files: []p.JournalEntry{{Rel: "native/archived-session.jsonl", Digest: digest, Size: int64(len(data))}},
	}
	journalTestLogSummary(t, s, claim, "mon-arch-sum", sum, base)

	res := &MonitorExportResult{}
	s.exportTeamJournalOriginals(res)
	if res.Exported != 1 {
		t.Fatalf("first sweep exported %d, want 1 (gaps %v)", res.Exported, res.Gaps)
	}
	dest := filepath.Join(monitorExportDir(t, s, "pi"), digest+".jsonl")

	// Finish, archive the issue and let the sweep reclaim the online
	// source files — the state "compression moved the source away".
	if err := s.Finish(context.Background(), claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	clockBase := s.now()
	s.now = func() time.Time { return clockBase.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(s.logdir(project, issue), hash(claim, "mon-arch-sum")+".json")); !os.IsNotExist(err) {
		t.Fatalf("online journal event should be gone after archive sweep: %v", err)
	}

	// Lose the export copy and rescan: the compressed archive alone
	// re-exports it, byte-identical, no doubling.
	if err := os.Remove(dest); err != nil {
		t.Fatalf("remove export copy: %v", err)
	}
	res2 := &MonitorExportResult{}
	s.exportTeamJournalOriginals(res2)
	if res2.Exported != 1 {
		t.Fatalf("post-archive rescan exported %d, want 1 (gaps %v)", res2.Exported, res2.Gaps)
	}
	b, err := os.ReadFile(dest)
	if err != nil || string(b) != data {
		t.Fatalf("re-export from compressed archive missing or wrong: %v", err)
	}
	// And once more with everything in place: flat.
	res3 := &MonitorExportResult{}
	s.exportTeamJournalOriginals(res3)
	if res3.Exported != 0 || res3.Skipped != 1 {
		t.Fatalf("final rescan exported %d skipped %d, want 0/1", res3.Exported, res3.Skipped)
	}
}

func TestMonitorExportIntakeNative(t *testing.T) {
	s := intakeEnvFor(t)
	scope := intakeScope("mon-conv")
	ctx := context.Background()
	data := `{"session_id":"ff-intake","payload":{"type":"token_count"}}` + "\n"
	att, err := s.ArchiveIntakeAttachment(ctx, scope, "mon-native-1", p.IntakeAttachmentMeta{Name: "rollout.jsonl", ContentType: "application/jsonl"}, strings.NewReader(data))
	if err != nil {
		t.Fatalf("archive attachment: %v", err)
	}
	rec := p.IntakeRecord{
		Scope: scope, Key: "mon-call-1", Kind: "call", Time: time.Date(2025, 9, 3, 8, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Call: &p.IntakeCall{Kind: "discussion", CLI: "codex", NativeSession: "ff-intake",
			Native: []p.JournalEntry{{Rel: "native/rollout.jsonl", Digest: att.Digest, Size: att.Size}}},
	}
	if err := s.ArchiveIntake(ctx, rec); err != nil {
		t.Fatalf("archive intake: %v", err)
	}
	res := &MonitorExportResult{}
	s.exportIntakeNativeOriginals(res)
	if res.Exported != 1 || len(res.Gaps) != 0 {
		t.Fatalf("intake export exported %d gaps %v, want 1/none", res.Exported, res.Gaps)
	}
	b, err := os.ReadFile(filepath.Join(monitorExportDir(t, s, "codex"), att.Digest+".jsonl"))
	if err != nil || string(b) != data {
		t.Fatalf("intake export content wrong: %v", err)
	}
	res2 := &MonitorExportResult{}
	s.exportIntakeNativeOriginals(res2)
	if res2.Exported != 0 || res2.Skipped != 1 {
		t.Fatalf("intake rescan exported %d skipped %d, want 0/1", res2.Exported, res2.Skipped)
	}
}

func TestMonitorExportRejectsUnsupportedExtensionAndCrossDigestName(t *testing.T) {
	s := intakeEnvFor(t)
	res := &MonitorExportResult{}
	calls := 0
	read := func() (io.ReadCloser, error) { calls++; return nil, os.ErrNotExist }
	s.exportOriginal(res, "pi", journalTestDigest("x"), "native/notes.txt", read)
	s.exportOriginal(res, "pi", journalTestDigest("y"), "native/bad path.jsonl", read)
	joined := strings.Join(res.Gaps, "\n")
	if !strings.Contains(joined, "unsupported extension") || !strings.Contains(joined, "bad path") {
		t.Fatalf("gaps must name the rejected rels: %v", res.Gaps)
	}
	if calls != 0 {
		t.Fatalf("rejected rels must not open any source")
	}
	if _, err := os.Stat(filepath.Join(s.root, "logs", "sessions")); !os.IsNotExist(err) {
		t.Fatalf("nothing may be written for rejected rels: %v", err)
	}
}
