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

func TestTeamQueryNoArgRosterUnchanged(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	tm.busy = map[string]bool{"dev": true}
	want := tm.roster()
	out, err := sess.invoke("cv_team", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if out != want {
		t.Fatalf("roster changed:\nwant %q\ngot  %q", want, out)
	}
}

func TestTeamQueryMemberStatus(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	tm.members["dev"].task = "修复登录表单"
	tm.busy = map[string]bool{"dev": true}
	tm.members["dev"].running = true // inside its model session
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

// memberState distinguishes the states staffing beyond the capacity
// produces: registered but queued, running, stopped and idle never blur.
func TestTeamQueryMemberStates(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	line := func() string {
		t.Helper()
		out, err := sess.invoke("cv_team", []byte(`{"member":"dev"}`))
		if err != nil {
			t.Fatal(err)
		}
		first, _, _ := strings.Cut(out, "\n")
		return first
	}
	tm.busy = map[string]bool{"dev": true}
	if got, want := line(), "dev (worker, queued)"; got != want {
		t.Fatalf("registered member misreported as %q, want %q", got, want)
	}
	tm.members["dev"].running = true
	if got, want := line(), "dev (worker, working)"; got != want {
		t.Fatalf("running member misreported as %q, want %q", got, want)
	}
	tm.members["dev"].stopped = true
	if got, want := line(), "dev (worker, stopped)"; got != want {
		t.Fatalf("stopped member misreported as %q, want %q", got, want)
	}
	tm.busy = map[string]bool{}
	tm.members["dev"].running = false
	tm.members["dev"].stopped = false
	if got, want := line(), "dev (worker, idle)"; got != want {
		t.Fatalf("idle member misreported as %q, want %q", got, want)
	}
}

func TestTeamQueryInvalidOffsetType(t *testing.T) {
	_, _, sess := newQuerySession(t)
	if _, err := sess.invoke("cv_team", []byte(`{"member":"dev","offset":"5"}`)); err == nil {
		t.Fatal("string offset accepted")
	}
}

func TestTeamQueryArtifactPagination(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	name := filepath.Join(tm.dir, "artifacts", "lead", "结果", "笔记.txt")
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
		args := `{"member":"lead","artifact":"结果/笔记.txt"`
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

func TestTeamQueryArtifactBinary(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	name := filepath.Join(tm.dir, "artifacts", "lead", "blob.bin")
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := append([]byte{0, 1, 2, 0}, []byte("payload")...)
	if err := os.WriteFile(name, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":"blob.bin"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, base64.StdEncoding.EncodeToString(raw)) {
		t.Fatalf("binary not base64: %q", out)
	}
	if strings.Contains(out, "next offset") {
		t.Fatal("final binary page should have no continuation marker")
	}
}

func TestTeamQueryBinaryPageBoundaryBase64(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	name := filepath.Join(tm.dir, "artifacts", "lead", "bin.bin")
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := bytes.Repeat([]byte{0xff}, queryChunk+1)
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
}

func TestTeamQuerySymlinkedArtifactsDirRejected(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	outside := filepath.Join(tm.dir, "unshared")
	if err := os.MkdirAll(filepath.Join(outside, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "dev", "secret.txt"), []byte("金丝雀秘密"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tm.dir, "members"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../unshared", filepath.Join(tm.dir, "artifacts")); err != nil {
		t.Fatal("symlink unsupported", err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"dev"}`))
	if err == nil {
		t.Fatalf("symlinked artifacts dir accepted: %q", out)
	}
	if strings.Contains(out, "secret.txt") || strings.Contains(out, "金丝雀秘密") {
		t.Fatalf("leaked unshared entries: %q", out)
	}
	if _, err := openArtifact(tm.dir, ".", "secret.txt"); err == nil {
		t.Fatal("member \".\" accepted")
	}
}

func TestTeamQueryArtifactRejected(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	dir := filepath.Join(tm.dir, "artifacts", "lead")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(tm.dir, "secret.txt")
	if err := os.WriteFile(outside, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal("symlink unsupported", err)
	}
	if err := os.Symlink(outside, filepath.Join(tm.dir, "artifacts", "evil")); err != nil {
		t.Fatal("symlink unsupported", err)
	}
	if err := mkFifo(filepath.Join(dir, "pipe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tm.dir, "artifacts", "plain.txt"), []byte("root file"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../secret.txt", "/etc/passwd", "escape.txt", "sub/../plain.txt", "pipe"} {
		if _, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":`+quoteJSON(name)+`}`)); err == nil {
			t.Fatalf("accepted %q", name)
		} else if strings.Contains(err.Error(), "nope") {
			t.Fatalf("leaked outside content for %q", name)
		}
	}
	if _, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":"plain.txt","offset":-1}`)); err == nil {
		t.Fatal("negative offset accepted")
	}
}

// TestTeamQuerySiblingTraversalRejected checks that a member cannot read a
// sibling member's artifacts via ../ traversal.
func TestTeamQuerySiblingTraversalRejected(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	sib := filepath.Join(tm.dir, "artifacts", "dev", "机密.txt")
	if err := os.MkdirAll(filepath.Dir(sib), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sib, []byte("金丝雀机密"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":"../dev/机密.txt"}`))
	if err == nil {
		t.Fatalf("sibling traversal accepted: %q", out)
	}
	if strings.Contains(out, "金丝雀机密") {
		t.Fatalf("leaked sibling content: %q", out)
	}
}

// TestTeamQueryRelativeSymlinkEscapeRejected checks that a relative symlink
// inside the member directory pointing outside it is rejected.
func TestTeamQueryRelativeSymlinkEscapeRejected(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	dir := filepath.Join(tm.dir, "artifacts", "lead")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(tm.dir, "secret.txt")
	if err := os.WriteFile(outside, []byte("金丝雀外泄"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../secret.txt", filepath.Join(dir, "esc.txt")); err != nil {
		t.Fatal("symlink unsupported", err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":"esc.txt"}`))
	if err == nil {
		t.Fatalf("relative symlink escape accepted: %q", out)
	}
	if strings.Contains(out, "金丝雀外泄") {
		t.Fatalf("leaked outside content: %q", out)
	}
}

// TestTeamQuerySymlinkedMemberRejected checks that a symlink standing in for
// a member's artifacts directory is rejected.
func TestTeamQuerySymlinkedMemberRejected(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	outside := filepath.Join(tm.dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "机密.txt"), []byte("金丝雀成员"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tm.dir, "artifacts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(tm.dir, "artifacts", "lead")); err != nil {
		t.Fatal("symlink unsupported", err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"lead","artifact":"机密.txt"}`))
	if err == nil {
		t.Fatalf("symlinked member accepted: %q", out)
	}
	if strings.Contains(out, "金丝雀成员") {
		t.Fatalf("leaked outside content: %q", out)
	}
}

func TestOpenArtifact(t *testing.T) {
	dir := t.TempDir()
	member := "成员"
	if err := os.MkdirAll(filepath.Join(dir, "artifacts", member), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "artifacts", member, "文件.txt"), []byte("内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openArtifact(dir, member, "文件.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 6)
	if _, err := f.Read(buf); err != nil || string(buf) != "内容" {
		t.Fatal(err, string(buf))
	}
	if _, err := openArtifact(dir, member, "../../etc/passwd"); err == nil {
		t.Fatal("traversal accepted")
	}
	if _, err := openArtifact(dir, member, "/etc/passwd"); err == nil {
		t.Fatal("absolute accepted")
	}
	if _, err := openArtifact(dir, "", ""); err == nil {
		t.Fatal("empty member accepted")
	}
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
