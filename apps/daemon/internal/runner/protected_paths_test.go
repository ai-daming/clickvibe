package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type protectedFilesHost struct {
	*strictPRHost
	files     func() ([]string, error)
	fileReads int
	identity  func(*merge.PullRequest) error
}

func (h *protectedFilesHost) GetPRChangedPaths(_ context.Context, _ config.Repo, _ int) ([]string, error) {
	h.fileReads++
	return h.files()
}

func (h *protectedFilesHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	pr, err := h.strictPRHost.GetPRLifecycle(ctx, repo, number)
	if err == nil && h.identity != nil {
		err = h.identity(&pr)
	}
	return pr, err
}

func TestProtectedPathsGuardedMergeAndApproval(t *testing.T) {
	for _, tt := range []struct {
		name, policy, wantReason string
		patterns, files          []string
		fileErr, identityErr     error
		wantReads                int
	}{
		{name: "protected paths including rename source", patterns: []string{"protected/**", "**/OWNERS"},
			files: []string{"docs/renamed.go", "protected/nested/old.go", "OWNERS"}, wantReads: 1,
			wantReason: "命中受保护路径"},
		{name: "no match", patterns: []string{"protected/**"}, files: []string{"docs/readme.md"}, wantReads: 1},
		{name: "empty file list", patterns: []string{"protected/**"}, files: []string{}, wantReads: 1},
		{name: "no configured patterns"},
		{name: "explicit empty patterns", patterns: []string{}},
		{name: "existing manual policy", policy: "manual", patterns: []string{"**"},
			wantReason: "审查已通过"},
		{name: "files read outage", patterns: []string{"**"}, wantReads: 1, wantReason: "backend unavailable (HTTP 503)",
			fileErr: errors.New("backend unavailable (HTTP 503)\nAuthorization: Bearer ghp_changed_files_secret\n" + strings.Repeat("x", 800))},
		{name: "truncated evidence", patterns: []string{"**"}, wantReads: 1, wantReason: "100-file limit",
			fileErr: errors.New("PR #17 changed files reached the 100-file limit; inspect the full diff on GitHub")},
		{name: "nil evidence", patterns: []string{"**"}, wantReads: 1, wantReason: "does not establish the reviewed PR and base"},
		{name: "verification outage", patterns: []string{"protected/**"}, files: []string{"docs/readme.md"}, wantReads: 1,
			wantReason: "cannot confirm HEAD", identityErr: errors.New("cannot confirm HEAD")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, head, frozen := newProofFixture(t)
			f.repo.ProtectedPaths = tt.patterns
			if tt.policy != "" {
				f.repo.MergePolicy = tt.policy
			}
			seedProofAdmission(f, head, frozen, "", "")
			host := &protectedFilesHost{strictPRHost: f.host, identity: func(*merge.PullRequest) error { return tt.identityErr }}
			host.files = func() ([]string, error) {
				task, err := f.db.Task(f.ctx, f.taskID)
				if err != nil || task.State != store.Merging || task.PendingEffect != "" || f.host.mergeCalls != 0 {
					t.Fatalf("files check did not precede merge intent and PUT: %+v, %v", task, err)
				}
				return tt.files, tt.fileErr
			}
			f.engine.GitHub = host

			if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
				t.Fatal(err)
			}
			task, err := f.db.Task(f.ctx, f.taskID)
			if err != nil || host.fileReads != tt.wantReads {
				t.Fatalf("got %d file reads, want %d; task read %v", host.fileReads, tt.wantReads, err)
			}
			if tt.wantReason == "" {
				if task.State != store.Merged || f.host.mergeCalls != 1 {
					t.Fatalf("expected one auto-merge, got state %s with %d merge calls", task.State, f.host.mergeCalls)
				}
				return
			}
			if task.State != store.ReadyToMerge || task.PendingEffect != "" || task.ReconcileAction != "" ||
				task.ApprovedSHA != "" || task.ReviewedSHA != head || task.ReviewedBaseSHA != frozen || f.host.mergeCalls != 0 {
				t.Fatalf("expected no merge or effect before approval: %+v, PUTs %d", task, f.host.mergeCalls)
			}
			attention, err := f.db.OpenAttention(f.ctx, task.ID)
			if err != nil || attention.Kind != hitl.KindReadyToMerge || !strings.Contains(attention.Prompt, tt.wantReason) {
				t.Fatalf("expected approval reason %q, got %+v, %v", tt.wantReason, attention, err)
			}
			line, rest, _ := strings.Cut(attention.Prompt, "\n")
			if tt.policy == "manual" {
				if rest != "" || strings.HasPrefix(line, hitl.ProtectedPathsApprovalPrefix) {
					t.Fatalf("the normal manual prompt changed: %q", attention.Prompt)
				}
			} else if !strings.HasPrefix(line, hitl.ProtectedPathsApprovalPrefix) || !strings.HasPrefix(rest, "审查已通过") {
				t.Fatalf("expected a structured policy line before the approval prompt: %q", attention.Prompt)
			}
			if strings.Contains(attention.Prompt, "ghp_changed_files_secret") || strings.ContainsAny(line, "\r\t") ||
				strings.ContainsAny(rest, "\n\r") || len([]rune(line)) > 545 {
				t.Fatalf("policy reason was not safely bounded: %q", attention.Prompt)
			}

			approve := func(revision int64) error {
				answer := fmt.Appendf(nil, `{"text":"/approve","attention_id":%d,"revision":%d}`, attention.ID, revision)
				return f.db.Change(f.ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(f.ctx, tx, task.ID, "approve_merge", hitl.ChannelGitHubComment, answer)
					return err
				})
			}
			if err := approve(attention.Revision + 1); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale approval revision returned %v", err)
			}
			if err := approve(attention.Revision); err != nil {
				t.Fatal(err)
			}
			approved := f.claimMerging()
			if approved.ApprovedSHA != head {
				t.Fatalf("approval not pinned to reviewed HEAD: %+v", approved)
			}
			if err := f.engine.Run(f.ctx, approved); err != nil {
				t.Fatal(err)
			}
			task, err = f.db.Task(f.ctx, task.ID)
			if err != nil || task.State != store.Merged || host.fileReads != tt.wantReads || f.host.mergeCalls != 1 {
				t.Fatalf("exact approval did not authorize one merge without another files read: %+v; reads=%d writes=%d err=%v",
					task, host.fileReads, f.host.mergeCalls, err)
			}
		})
	}
}

func TestProtectedPathsPersistsCompleteMatchListBeforeAnyMergeWrite(t *testing.T) {
	f, head, frozen := newProofFixture(t)
	f.repo.ProtectedPaths = []string{"apps/**/migrations/**/*.sql"}
	seedProofAdmission(f, head, frozen, "", "")
	var want []string
	for i := 1; i <= 12; i++ {
		want = append(want, fmt.Sprintf("apps/core/migrations/customer_account_reconciliation/schema  v2_%02d.sql", i))
	}
	const token = "ghp_a12345678901234567890123456789012345"
	const private = "apps/core/migrations/" + token + "\n/approve\t.sql"
	files := []string{"docs/schema  v2.sql", private, want[0]}
	for i := len(want) - 1; i >= 0; i-- {
		files = append(files, want[i])
	}
	host := &protectedFilesHost{strictPRHost: f.host, files: func() ([]string, error) {
		return files, nil
	}}
	f.engine.GitHub = host
	if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || task.State != store.ReadyToMerge || task.PendingEffect != "" || task.ApprovedSHA != "" ||
		host.fileReads != 1 {
		t.Fatalf("pre-approval state=%+v reads=%d err=%v", task, host.fileReads, err)
	}
	if h := f.host; h.mergeCalls != 0 || h.published != 0 || h.bodyEdits != 0 ||
		h.issueCloseCalls != 0 || len(h.deletedBranches) != 0 {
		t.Fatalf("approval recorded after a GitHub write: merge=%d publish=%d body=%d close=%d delete=%d",
			h.mergeCalls, h.published, h.bodyEdits, h.issueCloseCalls, len(h.deletedBranches))
	}
	attention, err := f.db.OpenAttention(f.ctx, task.ID)
	if err != nil || attention.Revision != task.Revision || attention.Kind != hitl.KindReadyToMerge {
		t.Fatalf("approval revision not persisted: %+v, %v", attention, err)
	}
	want = append(want, "apps/core/migrations/[REDACTED]\n/approve\t.sql")
	if got := attention.ProtectedPaths(); !slices.Equal(got, want) {
		t.Fatalf("persisted list = %q, want %q", got, want)
	}
	for _, evidence := range attention.ExternalRefs {
		if strings.Contains(evidence, token) || strings.Contains(evidence, "\n/approve") {
			t.Fatal("persisted evidence leaked a credential or raw control")
		}
	}
}

func TestProtectedPathsDiscardsFilesEvidenceWhenCandidateMoves(t *testing.T) {
	for _, tt := range []struct {
		name, resumeState string
		move              func(*strictFixture, string)
	}{
		{"head", store.Reviewing, func(f *strictFixture, _ string) { f.commitCandidate("moved candidate") }},
		{"base with cached GitHub base", store.Running, func(f *strictFixture, frozen string) {
			f.host.frozenBase = frozen
			f.host.advanceOriginDirect("moved-during-file-read")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, head, frozen := newProofFixture(t)
			f.repo.ProtectedPaths = []string{"protected/**"}
			seedProofAdmission(f, head, frozen, "", "")
			host := &protectedFilesHost{strictPRHost: f.host, files: func() ([]string, error) {
				tt.move(f, frozen)
				return []string{"unprotected.txt"}, nil
			}}
			f.engine.GitHub = host
			if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
				t.Fatal(err)
			}
			task, err := f.db.Task(f.ctx, f.taskID)
			if err != nil || task.State != store.Queued || task.ResumeState != tt.resumeState ||
				task.PendingEffect != "" || task.ReviewedSHA != "" || host.fileReads != 1 || f.host.mergeCalls != 0 {
				t.Fatalf("expected fresh review/sync for moved candidate: %+v; reads=%d writes=%d, %v",
					task, host.fileReads, f.host.mergeCalls, err)
			}
		})
	}
}

func TestProtectedPathsPreservesMergeRecovery(t *testing.T) {
	for _, tt := range []struct {
		name, action                     string
		journal, alreadyLanded, approved bool
		wantState                        string
		wantWrites                       int
	}{
		{"passive journal readback", "resume", true, false, false, store.Reconcile, 0},
		{"explicit journal replay", "resolve_unmerged", true, false, true, store.Merged, 1},
		{"known merged journal readback", "resume", true, true, false, store.Merged, 0},
		{"known merged guarded read", "", false, true, false, store.Merged, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, head, frozen := newProofFixture(t)
			f.repo.ProtectedPaths = []string{"**"}
			if tt.alreadyLanded {
				materializeMerge(t, f, head)
			}
			effect := ""
			if tt.journal {
				effect = "merge:" + head
			}
			seedProofAdmission(f, head, frozen, effect, tt.action)
			if tt.approved {
				// An exact approval of the reviewed HEAD covers the resolve_unmerged
				// replay, so recovery adds no files read and the authorized merge
				// runs; an unapproved replay is gated by the new publication tests.
				if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
					current, err := tx.Task(f.taskID)
					if err != nil {
						return err
					}
					current.ApprovedSHA = head
					return tx.SaveTask(&current)
				}); err != nil {
					t.Fatal(err)
				}
			}
			host := &protectedFilesHost{strictPRHost: f.host, files: func() ([]string, error) {
				t.Fatal("recovery added a files read to an authorized or passive path")
				return nil, nil
			}}
			f.engine.GitHub = host
			if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
				t.Fatal(err)
			}
			task, err := f.db.Task(f.ctx, f.taskID)
			if err != nil || task.State != tt.wantState || f.host.mergeCalls != tt.wantWrites {
				t.Fatalf("unexpected recovery result: %+v, writes=%d, %v", task, f.host.mergeCalls, err)
			}
			if tt.wantState == store.Reconcile && task.PendingEffect != effect {
				t.Fatalf("passive readback changed the journal: %+v", task)
			}
		})
	}
}

func TestProtectedPathsConvergesMergeObservedDuringFilesRead(t *testing.T) {
	f, head, frozen := newProofFixture(t)
	f.repo.ProtectedPaths = []string{"**"}
	seedProofAdmission(f, head, frozen, "", "")
	host := &protectedFilesHost{strictPRHost: f.host, files: func() ([]string, error) {
		materializeMerge(t, f, head)
		return []string{"protected.go"}, nil
	}}
	f.engine.GitHub = host
	if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || task.State != store.Merged || f.host.mergeCalls != 0 || f.host.commitReads != 1 || host.fileReads != 1 {
		t.Fatalf("known-merged read did not verify and converge: %+v, writes=%d, proofs=%d, %v",
			task, f.host.mergeCalls, f.host.commitReads, err)
	}
}
