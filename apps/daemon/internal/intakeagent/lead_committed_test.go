package intakeagent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLeadConfirmedSessionSurvivesFollowup(t *testing.T) {
	t.Run("pi", func(t *testing.T) {
		dir := t.TempDir()
		path, active := filepath.Join(dir, "pi.jsonl"), filepath.Join(dir, "pi-active.jsonl")
		if err := os.WriteFile(path, []byte("confirmed"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := stagePiDiscussion(path, active); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(active, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "confirmed" {
			t.Fatalf("dispatch lost committed session: %q %v", b, err)
		}
		if err := stagePiDiscussion(path, active); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(active); err != nil || string(b) != "confirmed" {
			t.Fatalf("retry reused failed turn: %q %v", b, err)
		}
	})
	for _, backend := range []string{"codex", "claude"} {
		t.Run(backend, func(t *testing.T) {
			l := &leadTurn{snap: filepath.Join(t.TempDir(), "repo")}
			home := t.TempDir()
			j, err := l.journal(home, backend, []string{"create_issue"})
			if err != nil {
				t.Fatal(err)
			}
			sub := "sessions"
			if backend == "claude" {
				sub = "projects"
			}
			witness := filepath.Join(home, sub, "confirmed.jsonl")
			if err := os.WriteFile(witness, []byte("approved"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := j.save("approved"); err != nil {
				t.Fatal(err)
			}
			if _, err := l.journal(t.TempDir(), backend, []string{"read"}); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(witness); err != nil || string(b) != "approved" {
				t.Fatalf("admission lost bound session: %q %v", b, err)
			}
		})
	}
}
