package team

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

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

func TestTeamQueryArtifactPagination(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	tm.members["成员"] = &member{id: "成员", role: "worker"}
	name := filepath.Join(tm.dir, "artifacts", "成员", "结果", "笔记.txt")
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("甲乙丙丁", 4096) // 48 KiB UTF-8 text
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	offset := ""
	pages := 0
	for {
		args := `{"member":"成员","artifact":"结果/笔记.txt"`
		if offset != "" {
			args += `,"offset":` + offset
		}
		page, err := sess.invoke("cv_team", []byte(args+`}`))
		if err != nil {
			t.Fatal(err)
		}
		pages++
		got.WriteString(pageBody(t, page))
		next, more := nextOffset(t, page)
		if !more {
			break
		}
		offset = strconv.FormatInt(next, 10)
		if pages > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
	if got.String() != body {
		t.Fatalf("reconstructed %d bytes, want %d bytes exact", got.Len(), len(body))
	}
}

func TestTeamQueryBinaryPageBoundaryBase64(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	name := filepath.Join(tm.dir, "artifacts", "lead", "bin.bin")
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := append(bytes.Repeat([]byte{0xff}, queryChunk), 0, 1, 2, 0)
	if err := os.WriteFile(name, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":"bin.bin"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "base64") {
		t.Fatalf("binary page not marked base64: %q", out)
	}
	next, more := nextOffset(t, out)
	if !more {
		t.Fatalf("no continuation marker on page 1: %q", out)
	}
	if next != queryChunk {
		t.Fatalf("next offset = %d, want %d", next, queryChunk)
	}
	body := pageBody(t, out)
	dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
	if err != nil {
		t.Fatalf("page 1 not valid base64 (%v): %q", err, body)
	}
	if len(dec) != queryChunk || !bytes.Equal(dec, raw[:queryChunk]) {
		t.Fatalf("page 1 decoded %d bytes, want %d exact 0xff bytes", len(dec), queryChunk)
	}
	last, err := sess.invoke("cv_team", []byte(fmt.Sprintf(`{"member":"lead","artifact":"bin.bin","offset":%d}`, next)))
	if err != nil || strings.Contains(last, "next offset") || strings.TrimSpace(pageBody(t, last)) != base64.StdEncoding.EncodeToString(raw[next:]) {
		t.Fatalf("bad final binary page %q: %v", last, err)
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
	link := func(target, path string) {
		t.Helper()
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(tm.dir, "secret.txt")
	write(outside)
	write(filepath.Join(lead, "plain.txt"))
	write(filepath.Join(dev, "机密.txt"))
	link(outside, filepath.Join(lead, "absolute"))
	link("../../secret.txt", filepath.Join(lead, "relative"))
	if err := mkFifo(filepath.Join(lead, "pipe")); err != nil {
		t.Fatal(err)
	}
	reject := func(args string) {
		t.Helper()
		out, err := sess.invoke("cv_team", []byte(args))
		if err == nil || strings.Contains(out+err.Error(), "金丝雀") || strings.Contains(out, "机密.txt") {
			t.Fatalf("unsafe query %s: %q %v", args, out, err)
		}
	}
	for _, name := range []string{"../secret.txt", "../dev/机密.txt", "/etc/passwd", "absolute", "relative", "sub/../plain.txt", "pipe"} {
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
	link("../private", dev)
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
	link("hidden", root)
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

func mkFifo(path string) error {
	return syscall.Mkfifo(path, 0o644)
}
