package team

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

func mustMkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func newQuerySession(t *testing.T) (*team, *member, *toolSession) {
	t.Helper()
	dir := t.TempDir()
	me := &member{id: "dev", role: "worker"}
	tm := &team{dir: dir, members: map[string]*member{"lead": {id: "lead", role: "lead"}, "dev": me}, inbox: map[string][]msg{}, res: map[string]*workResult{}}
	sess := newSession(context.Background(), tm, me, false)
	return tm, me, sess
}

func TestTeamQueryMemberStatus(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	tm.members["dev"].task = "修复登录表单"
	tm.busy = map[string]bool{"dev": true}
	if out, err := sess.invoke("cv_team", []byte("{}")); err != nil || out != tm.roster() {
		t.Fatalf("roster %q: %v", out, err)
	}
	for _, state := range []struct {
		busy, running, stopped bool
		want                   string
	}{
		{false, false, false, "idle"}, {true, true, true, "stopped"}, {true, false, false, "queued"}, {true, true, false, "working"},
	} {
		tm.busy["dev"] = state.busy
		tm.members["dev"].running = state.running
		tm.members["dev"].stopped = state.stopped
		out, err := sess.invoke("cv_team", []byte(`{"member":"dev"}`))
		first, _, _ := strings.Cut(out, "\n")
		if err != nil || first != "dev (worker, "+state.want+")" {
			t.Fatalf("member %+v: %q %v", state, out, err)
		}
	}
	tm.res["dev"] = &workResult{id: "dev", summary: "done: form fixed", commits: []string{"abc123"}, err: context.DeadlineExceeded}
	files := filepath.Join(tm.dir, "artifacts", "dev", "子目录")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "日志.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	tm.inbox["dev"] = []msg{{From: "lead", Text: "私密收件箱金丝雀"}}
	tm.members["dev"].hist = []string{"私密历史金丝雀"}
	out, err := sess.invoke("cv_team", []byte(`{"member":"dev"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"修复登录表单", "working", "done: form fixed", "abc123", "子目录/日志.txt"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	for _, leak := range []string{"金丝雀", "inbox"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked private data (%s): %q", leak, out)
		}
	}
	if _, err := sess.invoke("cv_team", []byte(`{"member":"ghost"}`)); err == nil {
		t.Fatal("unknown member accepted")
	}
}

func TestTeamQueryLiveActivity(t *testing.T) {
	tm, m, caller := newQuerySession(t)
	tm.order = []string{m.id}
	tm.busy = map[string]bool{m.id: true}
	tm.sink = &memSink{}
	m.running = true
	m.sessStart = time.Now().Add(-62 * time.Second)
	s := &toolSession{ctx: t.Context(), team: tm, me: m, prog: newProgressTracker()}
	m.prog = s.prog
	check := func(label string) {
		t.Helper()
		for _, args := range []string{`{}`, `{"member":"dev"}`} {
			out, err := caller.invoke("cv_team", []byte(args))
			if err != nil {
				t.Fatal(err)
			}
			if label == "" {
				if strings.Contains(out, "elapsed") || strings.Contains(out, "activity:") {
					t.Errorf("%s reported stale activity: %s", args, out)
				}
			} else if !strings.Contains(out, "activity: "+label) || !strings.Contains(out, "round elapsed: 1m") {
				t.Errorf("%s missing live %s activity or elapsed time: %s", args, label, out)
			}
			if strings.Contains(out, "supersecret") || len(out) > textBound+len("…[truncated]") {
				t.Errorf("%s leaked a credential or returned an oversized response", args)
			}
		}
	}
	check("")
	cmd := "go test --token=ghp_supersecret " + strings.Repeat("flags ", textBound)
	s.observeCommand(cmd, "started", "")
	check("go test")
	s.observeCommand(cmd, "completed", "ok")
	check("")
	s.prog.setActiveTool("team:call", "cv_exec")
	check("cv_exec")
	s.prog.setActiveTool("team:call", "cv_exec --token=ghp_supersecret "+strings.Repeat("flags ", textBound))
	check("")
	s.prog.setActiveTool("team:call", "cv_exec")
	m.stopped = true
	check("")
	m.stopped, m.running, tm.busy[m.id] = false, false, false
	m.sessStart = time.Time{}
	check("")
}

func TestTeamQueryOverlappingNativeActivity(t *testing.T) {
	tm, _, caller := newQuerySession(t)
	tm.sink = &memSink{}
	review := &member{id: "review", role: "reviewer", sessStart: time.Now(), prog: newProgressTracker()}
	tm.members[review.id] = review
	s := &toolSession{ctx: t.Context(), team: tm, me: review, prog: review.prog}
	first := modeltools.ToolReport{Stage: "started", Tool: "bash", CallID: "1", Args: []byte(`{"command":"go test ./internal/team"}`)}
	second := modeltools.ToolReport{Stage: "started", Tool: "bash", CallID: "2", Args: []byte(`{"command":"git diff"}`)}
	check := func(want string) {
		t.Helper()
		for _, args := range []string{`{}`, `{"member":"review"}`} {
			out, err := caller.invoke("cv_team", []byte(args))
			if err != nil || !strings.Contains(out, "review (reviewer, working) — activity: "+want+", round elapsed: ") {
				t.Errorf("%s missing %s: %s (%v)", args, want, out, err)
			}
		}
	}
	s.observeTool(first)
	s.observeTool(second)
	check("git diff")
	second.Stage = "failed"
	s.observeTool(second)
	check("go test")
}

func TestTeamQueryArtifactPagination(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	tm.members["成员"] = &member{id: "成员", role: "worker"}
	for _, tc := range []struct {
		member, path string
		raw          []byte
		binary       bool
	}{
		{"成员", "结果/笔记.txt", []byte(strings.Repeat("甲乙丙丁", 4096)), false},
		{"lead", "bin.bin", append(bytes.Repeat([]byte{0xff}, queryChunk), 0, 1, 2, 0), true},
	} {
		name := filepath.Join(tm.dir, "artifacts", tc.member, tc.path)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, tc.raw, 0644); err != nil {
			t.Fatal(err)
		}
		offset := 0
		for {
			args := fmt.Sprintf(`{"member":%q,"artifact":%q`, tc.member, tc.path)
			if offset != 0 {
				args += fmt.Sprintf(`,"offset":%d`, offset)
			}
			out, err := sess.invoke("cv_team", []byte(args+"}"))
			if err != nil {
				t.Fatal(err)
			}
			data := []byte(pageBody(t, out))
			if tc.binary {
				if !strings.Contains(out, "base64") {
					t.Fatalf("unmarked binary page: %s", out)
				}
				data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
				if err != nil {
					t.Fatal(err)
				}
			}
			end := offset + len(data)
			if end <= offset || end > len(tc.raw) || !bytes.Equal(data, tc.raw[offset:end]) {
				t.Fatalf("%s invalid data at %d", tc.path, offset)
			}
			next, more := nextOffset(t, out)
			if tc.binary && offset == 0 && end != queryChunk {
				t.Fatalf("binary page ended at %d", end)
			}
			if more != (end < len(tc.raw)) || more && next != int64(end) {
				t.Fatalf("%s page end=%d next=%d more=%v", tc.path, end, next, more)
			}
			if !more {
				break
			}
			offset = end
		}
	}
}

func TestTeamQueryArtifactRejected(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	root := filepath.Join(tm.dir, "artifacts")
	lead := mustMkdir(t, filepath.Join(root, "lead"))
	dev := mustMkdir(t, filepath.Join(root, "dev"))
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("金丝雀"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(tm.dir, "secret.txt")
	write(outside)
	write(filepath.Join(lead, "plain.txt"))
	write(filepath.Join(dev, "机密.txt"))
	absolute := testArtifactLink(t, outside, filepath.Join(lead, "absolute"))
	relative := testArtifactLink(t, "../../secret.txt", filepath.Join(lead, "relative"))
	if err := testArtifactSpecial(filepath.Join(lead, "pipe")); err != nil {
		t.Fatal(err)
	}
	reject := func(args string) {
		t.Helper()
		out, err := sess.invoke("cv_team", []byte(args))
		if err == nil || strings.Contains(out+err.Error(), "金丝雀") || strings.Contains(out, "机密.txt") {
			t.Fatalf("unsafe query %s: %q %v", args, out, err)
		}
	}
	for _, name := range []string{"../secret.txt", "../dev/机密.txt", "/etc/passwd", absolute, relative, "sub/../plain.txt", "pipe"} {
		reject(`{"member":"lead","artifact":` + quoteJSON(name) + `}`)
	}
	reject(`{"member":"lead","artifact":"plain.txt","offset":-1}`)
	reject(`{"member":"dev","offset":"5"}`)
	for _, bad := range [][2]string{{"lead", "../../secret.txt"}, {"lead", "/etc/passwd"}, {"", ""}, {".", "secret.txt"}} {
		if f, err := openArtifact(tm.dir, bad[0], bad[1]); err == nil {
			f.Close()
			t.Fatalf("opened %q", bad)
		}
	}
	// Each link points at a real, readable target.
	if err := os.Rename(dev, filepath.Join(tm.dir, "private")); err != nil {
		t.Fatal(err)
	}
	testArtifactLink(t, "../private", dev)
	reject(`{"member":"dev","artifact":"机密.txt"}`)
	if err := os.Remove(dev); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(tm.dir, "private"), dev); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(tm.dir, "hidden")); err != nil {
		t.Fatal(err)
	}
	testArtifactLink(t, "hidden", root)
	reject(`{"member":"dev"}`)
	reject(`{"member":"dev","artifact":"机密.txt"}`)
}

// nextOffset parses the trailing "[next offset: %d]" continuation marker.
func nextOffset(t *testing.T, page string) (int64, bool) {
	t.Helper()
	i := strings.LastIndex(page, "[next offset: ")
	if i < 0 {
		return 0, false
	}
	var n int64
	if _, err := fmt.Sscanf(page[i:], "[next offset: %d]", &n); err != nil {
		t.Fatalf("bad offset marker in %q: %v", page[max(0, len(page)-60):], err)
	}
	return n, true
}

// pageBody extracts the file content shown on one page, dropping the header
// and any continuation marker.
func pageBody(t *testing.T, page string) string {
	t.Helper()
	i := strings.Index(page, "):\n")
	if i < 0 {
		t.Fatalf("no page header in %q", page)
	}
	body := page[i+3:]
	if j := strings.LastIndex(body, "\n[next offset: "); j >= 0 {
		body = body[:j]
	}
	return body
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
