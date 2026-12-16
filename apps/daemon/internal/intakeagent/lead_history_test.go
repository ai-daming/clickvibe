package intakeagent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLeadNativeHistory(t *testing.T) {
	for _, tc := range []struct {
		backend string
		dir     string
	}{
		{backend: "codex", dir: "sessions"},
		{backend: "claude", dir: "projects"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			l := &leadTurn{snap: filepath.Join(t.TempDir(), "repo")}
			home := t.TempDir()
			j, err := l.journal(home, tc.backend, []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			if j.id != "" {
				t.Fatalf("fresh journal id = %q, want empty", j.id)
			}
			dir := filepath.Join(home, tc.dir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			witness := filepath.Join(dir, "witness.jsonl")
			if err := os.WriteFile(witness, []byte("legacy"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := j.save("test-session"); err != nil {
				t.Fatal(err)
			}

			j2, err := l.journal(t.TempDir(), tc.backend, []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			if j2.id != "test-session" {
				t.Fatalf("resumed journal id = %q, want test-session", j2.id)
			}
			if got, err := os.ReadFile(witness); err != nil || string(got) != "legacy" {
				t.Fatalf("read witness = %q, err %v", got, err)
			}

			// An interrupted CLI never saved, so a later journal starts fresh.
			interrupted := &leadTurn{snap: filepath.Join(t.TempDir(), "repo")}
			_, err = interrupted.journal(t.TempDir(), tc.backend, []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			j3, err := interrupted.journal(t.TempDir(), tc.backend, []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			if j3.id != "" {
				t.Fatalf("interrupted journal id = %q, want empty", j3.id)
			}

			j4, err := l.journal(t.TempDir(), tc.backend, []string{"ls"})
			if err != nil {
				t.Fatal(err)
			}
			if j4.id != "" {
				t.Fatalf("switched tools journal id = %q, want empty", j4.id)
			}
		})
	}
}
