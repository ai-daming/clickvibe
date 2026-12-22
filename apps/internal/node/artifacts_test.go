package node

// #640 local artifact confirmation before workspace reclaim: a Team output
// that crashed before archiveOutputs is the only copy and keeps the claim;
// a local output whose same content is readable in the issue's existing
// persistent artifact store (online or verified compressed archive) and has
// no pending flag lets the workspace reclaim proceed; pending protection,
// missing copies and corrupt copies are all covered.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func claimWithLocalArtifact(t *testing.T, runtime, claim string, now time.Time, body []byte, sharedDir bool) (dir, artifactDir, digest string) {
	t.Helper()
	dir = filepath.Join(runtime, claim)
	if err := os.MkdirAll(filepath.Join(dir, "wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spool.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "artifacts", "dev", "acceptance", "report.txt")
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	digest = hex.EncodeToString(sum[:])
	artifactDir = filepath.Join(t.TempDir(), "artifacts", "issuehash")
	if sharedDir {
		if err := os.MkdirAll(artifactDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := recordClaimArtifactDir(dir, artifactDir); err != nil {
			t.Fatal(err)
		}
	}
	ageDeadClaim(t, dir, now.Add(-2*time.Hour))
	return dir, artifactDir, digest
}

func ageDeadClaim(t *testing.T, dir string, old time.Time) {
	t.Helper()
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "spool.lock"), old, old); err != nil {
		t.Fatal(err)
	}
}

func workspaceEntry(t *testing.T, rep p.StorageReport, claim string) p.StorageEntry {
	t.Helper()
	e, ok := entryByLabel(rep, "session#"+p.RunSession(claim))
	if !ok {
		t.Fatalf("workspace entry missing: %+v", rep.Entries)
	}
	return e
}

// A local artifact whose exact content is readable in the shared store with
// no pending flag is redundant: preview marks the claim reclaimable and the
// sweep frees the workspace including the local copy while the shared copy
// stays readable.
func TestLocalArtifactsConfirmedCopyAllowsReclaim(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("c1", 24)
	body := []byte("confirmed formal report body")
	dir, artifactDir, digest := claimWithLocalArtifact(t, runtime, claim, now, body, true)
	if err := os.WriteFile(filepath.Join(artifactDir, digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	we := workspaceEntry(t, rep, claim)
	if !we.ConfirmedDead || we.Reason != claimReasonDead || we.EligibleAt == nil || we.EstimatedBytes == nil {
		t.Fatalf("confirmed local artifact must allow reclaim preview: %+v", we)
	}
	if *we.EstimatedBytes != we.Bytes {
		t.Fatalf("workspace estimate must include redundant local artifact bytes: %+v", we)
	}
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, os.RemoveAll)
	if failed || !rec.Happened || !rec.Known || rec.Bytes != we.Bytes {
		t.Fatalf("confirmed workspace reclaim must release the measured claim bytes: failed=%v %+v want %d", failed, rec, we.Bytes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("claim workspace must be reclaimed: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(artifactDir, digest)); err != nil || !bytes.Equal(raw, body) {
		t.Fatalf("shared persistent copy must remain readable: %q %v", raw, err)
	}
}

// A compressed shared archive copy of the same content is also a readable
// persistent copy and allows the workspace reclaim.
func TestLocalArtifactsConfirmedCompressedCopyAllowsReclaim(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("c2", 24)
	body := []byte("compressed formal report body")
	dir, artifactDir, digest := claimWithLocalArtifact(t, runtime, claim, now, body, true)
	if err := os.MkdirAll(filepath.Join(artifactDir, "archive"), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(artifactDir, "archive", digest+".gz"))
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	if _, err := zw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("claim with verified compressed shared copy must be reclaimed: %v", err)
	}
}

// Crash before archiveOutputs leaves only the local copy: no shared file
// exists, so the workspace (and its local evidence) is kept and the preview
// states why without an eligibility time or estimate.
func TestLocalArtifactsCrashBeforeArchiveKeepsWorkspace(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("c3", 24)
	body := []byte("only local copy")
	dir, artifactDir, digest := claimWithLocalArtifact(t, runtime, claim, now, body, true)
	// No shared digest file was ever archived.
	if _, err := os.Stat(filepath.Join(artifactDir, digest)); !os.IsNotExist(err) {
		t.Fatalf("fixture must have no archived copy: %v", err)
	}
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	we := workspaceEntry(t, rep, claim)
	if we.ConfirmedDead || we.Reason != claimReasonArtifactsUnconfirmed || we.EligibleAt != nil || we.EstimatedBytes != nil {
		t.Fatalf("unconfirmed local artifact must keep workspace with fixed reason: %+v", we)
	}
	var notes []string
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if failed || rec.Happened {
		t.Fatalf("unique local artifact must be a protective keep, not a reclaim/failure: %v %+v %v", failed, rec, notes)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "artifacts", "dev", "acceptance", "report.txt")); err != nil || !bytes.Equal(raw, body) {
		t.Fatalf("unique local artifact must remain readable: %q %v", raw, err)
	}
	// Without a recorded shared path (legacy/unknown ownership) it is also kept.
	claim2 := strings.Repeat("c4", 24)
	dir2, _, _ := claimWithLocalArtifact(t, runtime, claim2, now, []byte("legacy local copy"), false)
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if _, err := os.Stat(dir2); err != nil {
		t.Fatalf("local artifact without persistent-store path must stay: %v", err)
	}
}

// A pending protection flag in the shared store means the publication is
// not confirmed archived, even when the digest file is present: the local
// copy and workspace stay. A missing or corrupt shared copy is also kept;
// a corrupt shared copy is reported as a failed verification diagnostic.
func TestLocalArtifactsPendingMissingAndCorruptKept(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("c5", 24)
	body := []byte("pending local artifact body")
	dir, artifactDir, digest := claimWithLocalArtifact(t, runtime, claim, now, body, true)
	shared := filepath.Join(artifactDir, digest)
	if err := os.WriteFile(shared, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(artifactDir, ".pending"), 0o700); err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(artifactDir, ".pending", digest+"-identity")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if status, _ := confirmClaimArtifacts(dir); status != artifactCopyUnconfirmed {
		t.Fatalf("pending flag must make the copy unconfirmed: %v", status)
	}
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	if we := workspaceEntry(t, rep, claim); we.Reason != claimReasonArtifactsUnconfirmed || we.EligibleAt != nil {
		t.Fatalf("pending copy preview: %+v", we)
	}
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("pending publication must keep workspace: %v", err)
	}
	// Remove the pending flag and corrupt the shared copy: keep and diagnose.
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte("different bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep = collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	if we := workspaceEntry(t, rep, claim); we.ConfirmedDead || we.Reason != claimReasonArtifactsCorrupt || we.EligibleAt != nil || we.EstimatedBytes != nil {
		t.Fatalf("corrupt shared copy preview: %+v", we)
	}
	var notes []string
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if !failed || rec.Happened {
		t.Fatalf("corrupt shared copy must keep workspace and fail verification: %v %+v", failed, rec)
	}
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "corrupt") || strings.Contains(got, claim) || !strings.Contains(got, "claim#") {
		t.Fatalf("corrupt verification note must be readable and redacted: %v", notes)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "artifacts", "dev", "acceptance", "report.txt")); err != nil || !bytes.Equal(raw, body) {
		t.Fatalf("local evidence must survive corrupt shared copy: %q %v", raw, err)
	}
	// Restore the exact shared content: the next sweep verifies and reclaims.
	if err := os.WriteFile(shared, body, 0o600); err != nil {
		t.Fatal(err)
	}
	ageDeadClaim(t, dir, now.Add(-2*time.Hour))
	failed, _, rec = sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, os.RemoveAll)
	if failed || !rec.Happened {
		t.Fatalf("restored shared copy must allow reclaim: failed=%v %+v", failed, rec)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("workspace must be reclaimed after confirmation: %v", err)
	}
}

// The Team process records the shared artifact directory into the claim at
// start so the sweep can reuse the existing persistent store without any
// publish manifest.
func TestExecuteRecordsClaimArtifactDir(t *testing.T) {
	const token = "tok"
	claim := strings.Repeat("d1", 24)
	runtime := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/tick" {
			_ = json.NewEncoder(w).Encode(p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "9"}, ArtifactDir: filepath.Join(runtime, "shared")})
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	shared := filepath.Join(t.TempDir(), "shared")
	j := p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "9"}, ArtifactDir: shared}
	c := Config{Server: srv.URL, Runtime: runtime}
	if err := Execute(context.Background(), c, token, j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		got, recorded, err := readClaimArtifactDir(dir)
		if err != nil || !recorded || got != filepath.Clean(shared) {
			t.Fatalf("claim artifact dir record must be readable during run: %q %v %v", got, recorded, err)
		}
		return p.Result{Status: "ready"}, nil
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got, recorded, err := readClaimArtifactDir(filepath.Join(runtime, claim))
	if err != nil || !recorded || got != filepath.Clean(shared) {
		t.Fatalf("claim artifact dir record after run: %q %v %v", got, recorded, err)
	}
}

// The Server's artifact GC/compression and the Runner share the issue
// artifact directory's reflock. The sweep must not decide against a moving
// shared copy: it verifies and retires the redundant local copy under that
// same lock, re-reading the real state after a concurrent GC round.
func TestLocalArtifactsRevalidatedUnderSharedReflock(t *testing.T) {
	for _, tc := range []struct {
		name        string
		gcAction    func(t *testing.T, artifactDir, digest string, body []byte)
		wantReclaim bool
	}{
		{
			name: "GC expires shared copy before re-check",
			gcAction: func(t *testing.T, artifactDir, digest string, body []byte) {
				if err := os.Remove(filepath.Join(artifactDir, digest)); err != nil {
					t.Fatal(err)
				}
			},
			wantReclaim: false,
		},
		{
			name: "GC compresses shared copy before re-check",
			gcAction: func(t *testing.T, artifactDir, digest string, body []byte) {
				if err := os.MkdirAll(filepath.Join(artifactDir, "archive"), 0o700); err != nil {
					t.Fatal(err)
				}
				f, err := os.Create(filepath.Join(artifactDir, "archive", digest+".gz"))
				if err != nil {
					t.Fatal(err)
				}
				zw := gzip.NewWriter(f)
				if _, err := zw.Write(body); err != nil {
					t.Fatal(err)
				}
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(artifactDir, digest)); err != nil {
					t.Fatal(err)
				}
			},
			wantReclaim: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := t.TempDir()
			now := time.Now()
			claim := strings.Repeat("e1", 24)
			body := []byte("shared copy moves under GC")
			dir, artifactDir, digest := claimWithLocalArtifact(t, runtime, claim, now, body, true)
			if err := os.WriteFile(filepath.Join(artifactDir, digest), body, 0o600); err != nil {
				t.Fatal(err)
			}
			// Pretend the Server holds the issue reflock while deciding.
			lockPath := filepath.Join(artifactDir, ".reflock")
			hold, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close()
			if err := syscall.Flock(int(hold.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			var removeCalled bool
			remove := func(path string) error {
				if strings.Contains(path, "artifacts") && strings.HasSuffix(path, "report.txt") {
					removeCalled = true
				}
				return os.RemoveAll(path)
			}
			type outcome struct {
				failed bool
				rec    roundReclaim
			}
			done := make(chan outcome, 1)
			go func() {
				failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, remove)
				done <- outcome{failed, rec}
			}()
			// The sweep must block on the shared reflock before deciding.
			select {
			case got := <-done:
				t.Fatalf("sweep decided while the shared artifact reflock was held: %+v", got)
			case <-time.After(150 * time.Millisecond):
			}
			if removeCalled {
				t.Fatal("sweep removed local evidence before acquiring the shared reflock")
			}
			tc.gcAction(t, artifactDir, digest, body)
			hold.Close() // release the simulated GC section
			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("sweep did not resume after the shared reflock was released")
			}
			local := filepath.Join(dir, "artifacts", "dev", "acceptance", "report.txt")
			if tc.wantReclaim {
				if got.failed || !got.rec.Happened {
					t.Fatalf("compressed shared copy after re-check must allow reclaim: %+v", got)
				}
				if _, err := os.Stat(local); !os.IsNotExist(err) {
					t.Fatalf("local duplicate should be retired after confirmation: %v", err)
				}
			} else {
				if got.failed || got.rec.Happened {
					t.Fatalf("missing shared copy after re-check must keep workspace: %+v", got)
				}
				if raw, err := os.ReadFile(local); err != nil || !bytes.Equal(raw, body) {
					t.Fatalf("unique local evidence must survive a GC race: %q %v", raw, err)
				}
			}
		})
	}
}
