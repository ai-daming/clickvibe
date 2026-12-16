package intakeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
)

func TestLeadNativeSessionHeader(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		name string
		path string
		want string
	}{
		{"valid", write("valid.jsonl", `{"type":"session","id":"abc-123"}`+"\n"+`{"type":"message","id":"later"}`+"\n"), "abc-123"},
		{"malformed_first_later_session", write("malformed.jsonl", "not-json\n"+`{"type":"session","id":"later"}`+"\n"), ""},
		{"non_session_first_later_session", write("non-session.jsonl", `{"type":"message","id":"first"}`+"\n"+`{"type":"session","id":"later"}`+"\n"), ""},
		{"session_with_whitespace_id", write("space.jsonl", `{"type":"session","id":"bad id"}`+"\n"), ""},
		{"session_with_control_id", write("control.jsonl", `{"type":"session","id":"bad\u0007id"}`+"\n"), ""},
		{"session_with_empty_id", write("empty.jsonl", `{"type":"session","id":""}`+"\n"), ""},
		{"session_with_long_id", write("long.jsonl", `{"type":"session","id":"`+strings.Repeat("a", 129)+`"}`+"\n"), ""},
		{"empty_first_line", write("blank.jsonl", "\n"+`{"type":"session","id":"later"}`+"\n"), ""},
		{"oversized_header", write("oversized.jsonl", strings.Repeat("a", piSessionHeaderLimit+10)+"\n"), ""},
		{"missing", filepath.Join(dir, "missing.jsonl"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := piSessionID(tc.path); got != tc.want {
				t.Fatalf("piSessionID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLeadNativeJournalCollection(t *testing.T) {
	for _, backend := range []string{"codex", "claude"} {
		t.Run(backend, func(t *testing.T) {
			snap := filepath.Join(t.TempDir(), "repo")
			l1 := &leadTurn{snap: snap}
			j1, err := l1.journal(t.TempDir(), backend, []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			if l1.nativeID != "" {
				t.Fatalf("nativeID collected before save: %q", l1.nativeID)
			}
			if err := j1.save("old-session"); err != nil {
				t.Fatal(err)
			}
			if l1.nativeID != "old-session" {
				t.Fatalf("nativeID after save = %q, want old-session", l1.nativeID)
			}

			// Resuming an existing journal must not collect the old id.
			l2 := &leadTurn{snap: snap}
			j2, err := l2.journal(t.TempDir(), backend, []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			if j2.id != "old-session" {
				t.Fatalf("resumed journal id = %q, want old-session", j2.id)
			}
			if l2.nativeID != "" {
				t.Fatalf("resumed journal collected old id early: %q", l2.nativeID)
			}
			if err := j2.save(""); err == nil {
				t.Fatal("save accepted an empty id")
			}
			if l2.nativeID != "" {
				t.Fatalf("failed save collected id: %q", l2.nativeID)
			}
			if err := j2.save("fresh-session"); err != nil {
				t.Fatal(err)
			}
			if l2.nativeID != "fresh-session" {
				t.Fatalf("nativeID after save = %q, want fresh-session", l2.nativeID)
			}

			// A failed marker write must not collect the id.
			l3 := &leadTurn{snap: snap}
			j3 := &leadJournal{owner: l3, marker: filepath.Join(t.TempDir(), "absent", "last"), sig: "sig"}
			if err := j3.save("unwritten-session"); err == nil {
				t.Fatal("save succeeded with an unwritable marker")
			}
			if l3.nativeID != "" {
				t.Fatalf("failed marker write collected id: %q", l3.nativeID)
			}
		})
	}
}

func TestLeadNativeResultJSONIsolation(t *testing.T) {
	res := Result{
		Reply: "ok",
		NativeLead: &leadsession.Ref{
			Key: "workspace-key", ID: "native-id", BaseSHA: "base-sha",
			Repo: "owner/repo", Branch: "main", Backend: "pi", Provider: "provider", Model: "model",
		},
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"workspace-key", "native-id", "base-sha", "NativeLead", "native_lead"} {
		if strings.Contains(string(data), banned) {
			t.Fatalf("Result JSON leaked %q: %s", banned, data)
		}
	}
	var decoded Result
	if err := json.Unmarshal([]byte(`{"reply":"ok","NativeLead":{"key":"injected","id":"injected"}}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.NativeLead != nil {
		t.Fatalf("JSON input populated NativeLead: %+v", decoded.NativeLead)
	}
}

func TestLeadRefCLIKey(t *testing.T) {
	root := t.TempDir()
	l := &leadTurn{
		req:      Request{Repo: "owner/repo", BaseBranch: "main"},
		p:        &PiAgent{model: "test-model"},
		snap:     filepath.Join(root, "workspace-key", "repo"),
		sha:      "base-sha",
		nativeID: "native-id",
	}
	ctx := context.WithValue(context.Background(), leadKey{}, l)
	for _, backend := range []string{"pi", "codex", "claude"} {
		ref := nativeLeadRef(ctx, backend)
		if ref == nil {
			t.Fatalf("%s: nil ref", backend)
		}
		want := leadsession.Ref{
			Key: "workspace-key", ID: "native-id", BaseSHA: "base-sha",
			Repo: "owner/repo", Branch: "main", Backend: backend, Model: "test-model",
		}
		if *ref != want {
			t.Fatalf("%s: ref = %+v, want %+v", backend, *ref, want)
		}
	}
	if nativeLeadRef(context.Background(), "pi") != nil {
		t.Fatal("non-lead context returned a ref")
	}
	l.nativeID = ""
	if nativeLeadRef(ctx, "pi") != nil {
		t.Fatal("empty native id returned a ref")
	}
}
