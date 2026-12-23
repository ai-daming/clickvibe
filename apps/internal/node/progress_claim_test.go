package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// The Runner's ordinary claim path must advertise v2 progress capability now
// that Node and Team can restore it; queue-only polls keep the legacy shape.
func TestClaimSlotAdvertisesParallelProgressForOrdinaryClaimsOnly(t *testing.T) {
	t.Run("ordinary claim", func(t *testing.T) {
		var gotPath, gotHeader string
		c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotHeader = r.URL.Path, r.Header.Get(p.ProgressCapabilityHeader)
			_ = json.NewEncoder(w).Encode(p.Job{Claim: "work-1", Issue: p.Issue{ID: "1"}, ProgressFormat: p.ProgressFormatV2})
		})
		j, lock, err := c.claimSlot(t.Context(), cfg, 0)
		if err != nil || lock == nil || j.Claim != "work-1" || j.ProgressFormat != p.ProgressFormatV2 {
			t.Fatalf("ordinary claim: %+v %v %v", j, lock, err)
		}
		lock.Close()
		if gotPath != "/api/v1/exec/claim" || gotHeader != p.ProgressFormatV2 {
			t.Fatalf("ordinary claim sent %s with capability %q", gotPath, gotHeader)
		}
		c.initProgress(j)
		if c.progressFormat != p.ProgressFormatV2 || c.progressClaimed != nil {
			t.Fatalf("no-progress negotiated claim init = %q %+v", c.progressFormat, c.progressClaimed)
		}
	})
	t.Run("work claim while queue busy", func(t *testing.T) {
		var gotPath, gotHeader string
		c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotHeader = r.URL.Path, r.Header.Get(p.ProgressCapabilityHeader)
			_ = json.NewEncoder(w).Encode(p.Job{Claim: "work-2", Issue: p.Issue{ID: "2"}})
		})
		queue, err := lockTask(queuePath(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer queue.Close()
		j, lock, err := c.claimSlot(t.Context(), cfg, 0)
		if err != nil || lock == nil || j.Claim != "work-2" {
			t.Fatalf("work claim: %+v %v %v", j, lock, err)
		}
		lock.Close()
		if gotPath != "/api/v1/exec/claim/work" || gotHeader != p.ProgressFormatV2 {
			t.Fatalf("work claim sent %s with capability %q", gotPath, gotHeader)
		}
	})
	t.Run("queue claim stays legacy", func(t *testing.T) {
		var gotPath, gotHeader string
		c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotHeader = r.URL.Path, r.Header.Get(p.ProgressCapabilityHeader)
			_ = json.NewEncoder(w).Encode(p.Job{Claim: "queue-1", Issue: p.Issue{ID: "3"}, Queue: &p.QueueVerify{}})
		})
		j, queue, err := c.claimSlot(t.Context(), cfg, cfg.Capacity)
		if err != nil || queue == nil || j.Claim != "queue-1" || j.Queue == nil {
			t.Fatalf("queue claim: %+v %v %v", j, queue, err)
		}
		queue.Close()
		if gotPath != "/api/v1/exec/claim/queue" || gotHeader != "" {
			t.Fatalf("queue claim sent %s with capability %q", gotPath, gotHeader)
		}
	})
	t.Run("legacy server ignores capability", func(t *testing.T) {
		c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(p.ProgressCapabilityHeader) != p.ProgressFormatV2 {
				t.Error("ordinary claim did not advertise v2")
			}
			// An older Server ignores the header and returns no progress
			// negotiation; the Runner accepts the legacy job unchanged.
			_ = json.NewEncoder(w).Encode(p.Job{Claim: "legacy-1", Issue: p.Issue{ID: "4"}})
		})
		j, lock, err := c.claimSlot(t.Context(), cfg, 0)
		if err != nil || lock == nil || j.Claim != "legacy-1" || j.ProgressFormat != "" || j.Progress != nil {
			t.Fatalf("legacy claim: %+v %v %v", j, lock, err)
		}
		lock.Close()
		c.initProgress(j)
		if c.progressFormat != "" || c.progressClaimed != nil || c.progressParallel {
			t.Fatalf("legacy claim init = %q %+v %v", c.progressFormat, c.progressClaimed, c.progressParallel)
		}
	})
}

const (
	childProgressRuntime = "CV_TEST_PROGRESS_CHILD_RUNTIME"
	childProgressServer  = "CV_TEST_PROGRESS_CHILD_SERVER"
)

// The hidden Team child receives the whole claimed Job over stdin. Both a
// negotiated v2 snapshot and a legacy v1 progress block must survive that
// main-process to child-process handoff intact, and the raw sink stays a
// ProgressSaver.
func TestChildReceivesNegotiatedProgressFields(t *testing.T) {
	if runtime := os.Getenv(childProgressRuntime); runtime != "" {
		cfg := beatConfig(1, 1)
		cfg.Runtime, cfg.Server = runtime, os.Getenv(childProgressServer)
		err := Child(context.Background(), cfg, "key", os.Stdin,
			func(_ context.Context, job p.Job, _ p.Models, _ string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
				if _, ok := sink.(p.ProgressSaver); !ok {
					return p.Result{}, errors.New("child sink lost ProgressSaver")
				}
				b, err := json.Marshal(job)
				if err != nil {
					return p.Result{}, err
				}
				return p.Result{Status: "no_changes", Summary: string(b)}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	type outcome struct {
		job  p.Job
		err  error
		done bool
	}
	results := make(chan outcome, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/event", "/api/v1/exec/tick":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte("{}"))
		case "/api/v1/exec/result":
			var res p.Result
			err := json.NewDecoder(r.Body).Decode(&res)
			out := outcome{err: err}
			if err == nil {
				out.err = json.Unmarshal([]byte(res.Summary), &out.job)
				out.done = true
			}
			results <- out
			_, _ = w.Write([]byte("{}"))
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name     string
		claim    string
		job      p.Job
		wantJobs func(t *testing.T, got p.Job)
	}{
		{
			name:  "v2 negotiated snapshot",
			claim: strings.Repeat("ab", 24),
			job: p.Job{
				ProgressFormat: p.ProgressFormatV2,
				Progress: &p.JobProgress{
					Ref:       p.ProgressRefNamespace + strings.Repeat("12", 32),
					Start:     strings.Repeat("a", 40),
					Candidate: strings.Repeat("b", 40),
					Base:      strings.Repeat("c", 40),
					Digest:    strings.Repeat("d", 64),
					Version:   strings.Repeat("e", 40),
				},
				WorkerProgress: []p.WorkerProgressSummary{{
					Source:           p.WorkerSource{Session: strings.Repeat("f", 32), Member: "w", Delegation: 1},
					Task:             "implement",
					ApplicableDigest: strings.Repeat("d", 64),
				}},
			},
			wantJobs: func(t *testing.T, got p.Job) {
				if got.ProgressFormat != p.ProgressFormatV2 || got.Progress == nil ||
					got.Progress.Start != strings.Repeat("a", 40) ||
					got.Progress.Candidate != strings.Repeat("b", 40) ||
					got.Progress.Version != strings.Repeat("e", 40) ||
					len(got.WorkerProgress) != 1 || got.WorkerProgress[0].Source.Member != "w" ||
					got.WorkerProgress[0].ApplicableDigest != strings.Repeat("d", 64) {
					t.Fatalf("child v2 job = %+v", got)
				}
			},
		},
		{
			name:  "legacy protocol and v1 progress",
			claim: strings.Repeat("cd", 24),
			job: p.Job{
				Progress: &p.JobProgress{
					Ref:       p.ProgressRefNamespace + strings.Repeat("34", 32),
					Candidate: strings.Repeat("b", 40),
					Base:      strings.Repeat("c", 40),
					Digest:    strings.Repeat("d", 64),
					Sources:   []string{strings.Repeat("b", 40)},
					Version:   strings.Repeat("e", 40),
				},
			},
			wantJobs: func(t *testing.T, got p.Job) {
				if got.ProgressFormat != "" || got.Progress == nil ||
					got.Progress.Candidate != strings.Repeat("b", 40) ||
					len(got.Progress.Sources) != 1 || got.Progress.Sources[0] != strings.Repeat("b", 40) ||
					len(got.WorkerProgress) != 0 {
					t.Fatalf("child legacy job = %+v", got)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := t.TempDir()
			job := tc.job
			job.Claim = tc.claim
			job.Project = p.Project{Name: "demo", Base: "main"}
			job.Issue = p.Issue{ID: "803"}
			job.Branch = "clickvibe/test"

			cfg := beatConfig(1, 1)
			cfg.Runtime = runtime
			lock, err := lockTask(teamPath(cfg, job))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChildReceivesNegotiatedProgressFields$")
			cmd.Env = append(os.Environ(),
				childProgressRuntime+"="+runtime,
				childProgressServer+"="+srv.URL)
			cmd.ExtraFiles = []*os.File{lock}
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(input).Encode(job); err != nil {
				t.Fatal(err)
			}
			input.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatalf("child failed: %v", err)
			}
			select {
			case out := <-results:
				if out.err != nil || !out.done {
					t.Fatalf("child result: %+v", out)
				}
				if out.job.Claim != tc.claim || out.job.Project.Name != "demo" || out.job.Issue.ID != "803" {
					t.Fatalf("child job identity = %+v", out.job)
				}
				tc.wantJobs(t, out.job)
			default:
				t.Fatal("child delivered no result")
			}
			// The parent-process encoding matches start's json.Marshal job
			// stream; confirm it did not drop fields before the child read.
			if _, err := os.Stat(filepath.Join(runtime, tc.claim)); err != nil {
				t.Fatalf("child did not execute in its claim directory: %v", err)
			}
		})
	}
}

// The first save on a negotiated claim with no prior progress and the later
// save that clears its last pending Worker both travel through the regular
// bundle/CAS progress channel without losing the confirmed expectation.
func TestParallelProgressClearsLastWorkerAfterFirstNoProgressSave(t *testing.T) {
	token, claim := "progress-secret-token", strings.Repeat("ef", 24)
	serverRepo := initGitRepo(t, t.TempDir())
	base := headSHAOf(t, serverRepo)
	local := cloneClaimRepo(t, serverRepo)
	if err := os.WriteFile(filepath.Join(local, "work.txt"), []byte("work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, local, "add", "work.txt")
	gitRun(t, local, "commit", "-qm", "worker work")
	head := headSHAOf(t, local)
	meta := p.ProgressCommitMeta{
		Start: base, Base: base, Digest: strings.Repeat("d", 64),
		Workers: []p.ProgressWorker{{Session: p.RunSession(claim), Member: "w", Delegation: 1, Start: base, Head: head}},
	}
	f := newProgressFixture(t, serverRepo, token, claim, base)
	writer := NewClient(f.srv.URL, token, claim, t.TempDir())
	writer.initProgress(p.Job{Issue: p.Issue{ID: "803"}, ProgressFormat: p.ProgressFormatV2})
	if err := writer.SaveProgress(t.Context(), local, meta, ""); err != nil {
		t.Fatalf("first no-progress save: %v", err)
	}
	first := f.uploadsSnapshot()[0].Progress
	if first.Expect != "" || first.Start != base || first.Version == "" {
		t.Fatalf("first upload = %+v", first)
	}
	cleared := meta
	cleared.Workers = nil
	if err := writer.SaveProgress(t.Context(), local, cleared, ""); err != nil {
		t.Fatalf("clear last worker: %v", err)
	}
	uploads := f.uploadsSnapshot()
	if len(uploads) != 2 {
		t.Fatalf("uploads = %d, want 2", len(uploads))
	}
	second := uploads[1].Progress
	if second.Expect != first.Version || second.Version == first.Version || second.Start != base || second.Candidate != "" {
		t.Fatalf("cleared upload = %+v, first %+v", second, first)
	}
	if got := progressRefValue(t, serverRepo, second.Ref); got != second.Version {
		t.Fatalf("progress ref = %s, want %s", got, second.Version)
	}
	parents := strings.Fields(gitRun(t, serverRepo, "show", "-s", "--format=%P", second.Version))
	if !slices.Equal(parents, []string{base}) {
		t.Fatalf("cleared snapshot parents = %v, want [%s]", parents, base)
	}
	if kind := strings.TrimSpace(gitRun(t, serverRepo, "cat-file", "-t", head)); kind != "commit" {
		t.Fatalf("cleared snapshot lost the withdrawn commit object: %q", kind)
	}
}
