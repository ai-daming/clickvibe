package runner

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writePiSource(t *testing.T, topicDir, header, body string) string {
	t.Helper()
	src := filepath.Join(topicDir, "pi.jsonl")
	if err := os.WriteFile(src, []byte(header+"\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestAdoptDiscussionPi(t *testing.T) {
	topicDir, sessionDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	cwd := filepath.Join(topicDir, "repo")
	header := `{"type":"session","version":7,"id":"` + id + `","timestamp":"2025-01-01T00:00:00Z","future":{"keep":true},"cwd":"` + cwd + `"}`
	body := strings.Repeat(`{"type":"message","id":"m1","pad":"`+strings.Repeat("x", 200)+`"}`+"\n", 2000) + "not-json-at-all\n"
	src := writePiSource(t, topicDir, header, body)

	if err := adoptDiscussionPi(topicDir, sessionDir, workDir, id); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	p, err := piSession(sessionDir, id, workDir)
	if err != nil || strings.Contains(p, topicDir) {
		t.Fatalf("piSession: %q %v", p, err)
	}
	content, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	nl := bytes.IndexByte(content, '\n')
	if nl < 0 || string(content[nl+1:]) != body {
		t.Fatal("target body changed")
	}
	var gotHeader map[string]json.RawMessage
	if err := json.Unmarshal(content[:nl], &gotHeader); err != nil {
		t.Fatalf("target header: %v", err)
	}
	var gotCwd string
	if err := json.Unmarshal(gotHeader["cwd"], &gotCwd); err != nil || gotCwd != workDir {
		t.Fatalf("cwd not rewritten: %q %v", gotCwd, err)
	}
	if string(gotHeader["version"]) != "7" ||
		string(gotHeader["timestamp"]) != `"2025-01-01T00:00:00Z"` ||
		string(gotHeader["future"]) != `{"keep":true}` {
		t.Fatalf("header fields not preserved: %v", gotHeader)
	}
	if p2, err := piSession(sessionDir, id, workDir); err != nil || p2 != p {
		t.Fatalf("piSession not unique: %q %q %v", p, p2, err)
	}
	args, err := piArgs(SessionConfig{SessionID: id, SessionDir: sessionDir, WorkDir: workDir})
	if err != nil || !strings.Contains(strings.Join(args, " "), "--session "+p) {
		t.Fatalf("piArgs: %v %v", args, err)
	}
	if !strings.Contains(strings.Join(args, " "), "--tools read,bash,edit,write") {
		t.Fatalf("resumed Lead inherited read-only discussion tools: %q", args)
	}
	ro, err := piArgs(SessionConfig{SessionID: id, SessionDir: sessionDir, WorkDir: workDir, ReadOnly: true})
	if err != nil || !strings.Contains(strings.Join(ro, " "), "--tools read,grep,find,ls") || strings.Contains(strings.Join(ro, " "), "bash") {
		t.Fatalf("read-only tools changed: %v %v", ro, err)
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != header+"\n"+body {
		t.Fatalf("source changed: %v", err)
	}

	marker := `{"type":"message","id":"continued"}`
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(marker + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := adoptDiscussionPi(topicDir, sessionDir, workDir, id); err != nil {
		t.Fatalf("re-adopt: %v", err)
	}
	if got, err := os.ReadFile(p); err != nil || !strings.Contains(string(got), marker) {
		t.Fatalf("adopt overwrote continued session: %q %v", got, err)
	}
}

func TestAdoptDiscussionPiRejectsBadHeader(t *testing.T) {
	id := "11111111-1111-4111-8111-111111111111"
	cases := []struct {
		name   string
		header func(topicDir string) string
	}{
		{"invalid header", func(string) string { return "not-json" }},
		{"wrong type", func(topicDir string) string {
			return `{"type":"message","id":"` + id + `","cwd":"` + filepath.Join(topicDir, "repo") + `"}`
		}},
		{"wrong id", func(topicDir string) string {
			return `{"type":"session","id":"22222222-2222-4222-8222-222222222222","cwd":"` + filepath.Join(topicDir, "repo") + `"}`
		}},
		{"wrong cwd", func(topicDir string) string {
			return `{"type":"session","id":"` + id + `","cwd":"` + filepath.Join(topicDir, "other") + `"}`
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			topicDir, sessionDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()
			writePiSource(t, topicDir, tc.header(topicDir), `{"type":"message"}`+"\n")
			if err := adoptDiscussionPi(topicDir, sessionDir, workDir, id); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestAdoptDiscussionPiRejectsOtherRepoParent(t *testing.T) {
	topicDir, sessionDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	otherParent := t.TempDir()
	if err := os.Mkdir(filepath.Join(otherParent, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","id":"` + id + `","cwd":"` + filepath.Join(otherParent, "repo") + `"}`
	writePiSource(t, topicDir, header, `{"type":"message"}`+"\n")
	if err := adoptDiscussionPi(topicDir, sessionDir, workDir, id); err == nil {
		t.Fatal("expected error for repo with another parent")
	}
}

func TestAdoptDiscussionPiExistingTargetDifferentWorkDir(t *testing.T) {
	topicDir, sessionDir, workDir, otherWorkDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	header := `{"type":"session","id":"` + id + `","cwd":"` + filepath.Join(topicDir, "repo") + `"}`
	writePiSource(t, topicDir, header, `{"type":"message"}`+"\n")
	if err := adoptDiscussionPi(topicDir, sessionDir, workDir, id); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if err := adoptDiscussionPi(topicDir, sessionDir, otherWorkDir, id); err == nil {
		t.Fatal("expected error for existing target with different workDir")
	}
}

func TestAdoptDiscussionPiConcurrentRetry(t *testing.T) {
	topicDir, sessionDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	header := `{"type":"session","id":"` + id + `","cwd":"` + filepath.Join(topicDir, "repo") + `"}`
	body := strings.Repeat(`{"type":"message","id":"m1"}`+"\n", 1000)
	writePiSource(t, topicDir, header, body)

	run := func() {
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- adoptDiscussionPi(topicDir, sessionDir, workDir, id)
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("adopt: %v", err)
			}
		}
	}
	run()
	matches, err := filepath.Glob(filepath.Join(sessionDir, "*_"+id+".jsonl"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("targets: %v %v", matches, err)
	}
	p := matches[0]
	content, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	nl := bytes.IndexByte(content, '\n')
	if nl < 0 || string(content[nl+1:]) != body {
		t.Fatal("concurrent copy damaged body")
	}

	marker := `{"type":"message","id":"appended"}`
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(marker + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	run()
	matches, err = filepath.Glob(filepath.Join(sessionDir, "*_"+id+".jsonl"))
	if err != nil || len(matches) != 1 || matches[0] != p {
		t.Fatalf("targets after retry: %v %v", matches, err)
	}
	if got, err := os.ReadFile(p); err != nil || !strings.Contains(string(got), marker) {
		t.Fatalf("retry lost appended record: %q %v", got, err)
	}
}
