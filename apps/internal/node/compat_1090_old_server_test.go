package node

// Issue #1090 双向版本兼容验收 · 链路一：新 Runner × 旧 Server。
//
// docs/design/team-identities-and-capabilities.zh-CN.md 第五章：当新 Runner
// 连接旧 Server（claim 响应没有 identity_snapshot 字段）时，Runner 继续回退
// 读取本地 models.specialists 与本地 Skills 路径，Team 实际按本地配置运行。
//
// 本测试通过真实本地 HTTP（httptest 上的 /api/v1/exec/ 路由族）和一个代表
// 性旧协议形状——claim 响应体是不含 identity_snapshot 的旧字段集——驱动完整
// 生产链路：node.Client.Claim 真实领单 → node.Execute → team.Dispatch →
// team.Run。本地 specialist 挂一个磁盘 skill 文件，断言成员的实际模型输入
// （fake 模型脚本落盘的 stdin）里出现本地专业指引与 skill 文件内容，且旧
// Server 下发的任务能走完 ready 交付。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const compatToken = "compat-1090-secret"

func compatExec(t *testing.T, args []string, env []string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), env...)
	// Stdout only: on a managed host the shim /usr/bin/git can emit xcrun
	// cache warnings on stderr even when it succeeds, which must never enter
	// a consumed SHA or path. On failure the stderr rides the ExitError.
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("git %v: %v\nstdout: %s\nstderr: %s", args, err, out, exitErr.Stderr)
		}
		t.Fatalf("git %v: %v\nstdout: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// compatRepo prepares one local git repo with a first commit on main.
func compatRepo(t *testing.T) (repo, base string) {
	t.Helper()
	repo = filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
	run := func(args ...string) string {
		t.Helper()
		return compatExec(t, append([]string{"-C", repo}, args...), env)
	}
	run("init", "--template=", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-qm", "base")
	return repo, run("rev-parse", "HEAD")
}

// compatGit runs one git command in repo and returns trimmed stdout.
func compatGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	return compatExec(t, append([]string{"-C", repo}, args...), nil)
}

// compatScript records every model stdin to disk and answers one scripted
// MCP tool call per turn, the same way the team package's fixture models do.
func compatScript(t *testing.T, bin, name, pre string, lines []string) []string {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(bin, name+".lines")
	if err := os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=0
if [ -f "$d.n" ]; then read -r n < "$d.n" || n=0; fi
n=$((n+1))
echo "$n" > "$d.n" || exit 21
cat > "$d.in-$n.md" || exit 21
%s
params=""
i=0
while IFS= read -r line || [ -n "$line" ]; do
  i=$((i+1))
  if [ "$i" = "$n" ]; then params=$line; break; fi
done < %q
if [ -n "$params" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo "Completed the tool request"
`, data, pre, data)
	script := filepath.Join(bin, name)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

func compatReadInput(t *testing.T, bin, name, n string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bin, name+".lines.in-"+n+".md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// compatOldServer is the representative old Server: the claim route hands
// out one queued job whose wire form is the old protocol shape — an object
// with the legacy claim fields and no identity_snapshot key — plus the
// plain event/tick/result routes an old Server already had.
type compatOldServer struct {
	t       *testing.T
	repo    string
	base    string
	issue   p.Issue
	srv     *httptest.Server
	backend http.Handler
	jobs    []json.RawMessage
	results []p.Result
}

func newCompatOldServer(t *testing.T, repo, base string, oldJobJSON []byte) *compatOldServer {
	t.Helper()
	f := &compatOldServer{t: t, repo: repo, base: base, issue: p.Issue{ID: "C-1", Title: "compat", Body: "goal"}}
	f.jobs = append(f.jobs, oldJobJSON)
	gitPath := strings.TrimSpace(compatGit(t, repo, "--exec-path"))
	f.backend = &cgi.Handler{
		Path: filepath.Join(gitPath, "git-http-backend"),
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(repo),
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=uploadpack.allowAnySHA1InWant",
			"GIT_CONFIG_VALUE_0=true",
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *compatOldServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+compatToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/api/v1/exec/" + p.ClaimWork:
		if len(f.jobs) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		job := f.jobs[0]
		f.jobs = f.jobs[1:]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(job)
		return
	case "/api/v1/exec/tick", "/api/v1/exec/event":
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/base":
		_ = json.NewEncoder(w).Encode(f.base)
		return
	case "/api/v1/exec/issue":
		_ = json.NewEncoder(w).Encode(f.issue)
		return
	case "/api/v1/exec/result":
		var res p.Result
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(b, &res); err != nil {
			http.Error(w, "bad result", http.StatusBadRequest)
			return
		}
		f.results = append(f.results, res)
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path == "/api/v1/exec/"+p.ExecBundlePath {
		// An old Server accepts the candidate/progress multipart upload; a
		// compatibility fixture records a delivered result meta only.
		reader, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "invalid multipart", http.StatusBadRequest)
			return
		}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, "bad multipart", http.StatusBadRequest)
				return
			}
			body, _ := io.ReadAll(io.LimitReader(part, 64<<20))
			if part.FormName() == "meta" {
				var meta struct {
					Result p.Result `json:"result"`
				}
				if e := json.Unmarshal(body, &meta); e == nil && meta.Result.Status != "" {
					f.results = append(f.results, meta.Result)
				}
				if meta.Result.Status == "" {
					var res p.Result
					if e := json.Unmarshal(body, &res); e == nil && res.Status != "" {
						f.results = append(f.results, res)
					}
				}
			}
			if part.FormName() == "result" {
				var res p.Result
				if e := json.Unmarshal(body, &res); e == nil && res.Status != "" {
					f.results = append(f.results, res)
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/exec/git/") {
		r.URL.Path = "/" + filepath.Base(f.repo) + strings.TrimPrefix(r.URL.Path, "/api/v1/exec/git")
		f.backend.ServeHTTP(w, r)
		return
	}
	// Reads this old Server does not model answer JSON null.
	_, _ = w.Write([]byte("null"))
}

// TestCompat1090NewRunnerOldServerLocalFallback: the claim response is the
// old protocol shape (no identity_snapshot on the wire), the new Runner's
// real claim client accepts it, and the Team actually runs the Runner-local
// specialists and disk skill files — the member prompt carries the local
// specialist guidance and the skill body, and the run reaches a ready
// delivery against the old Server routes.
func TestCompat1090NewRunnerOldServerLocalFallback(t *testing.T) {
	useTeamSandboxStandin(t)
	repo, base := compatRepo(t)
	// The fixture scripts must live inside the run's sandbox-writable set:
	// the team serves the inherited GOCACHE, so the fake-bin tree roots in
	// a test-owned GOCACHE — including on CI, where the Go tool's default
	// cache is not exported to the test process and resolving it would
	// point at a directory that does not exist (the same isolation the
	// e2e recovery fixtures use).
	cacheRoot := t.TempDir()
	t.Setenv("GOCACHE", cacheRoot)
	bin, err := os.MkdirTemp(cacheRoot, "compat1090-bin-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(bin) })
	skillsDir := filepath.Join(t.TempDir(), "skills")
	skillFile := filepath.Join(skillsDir, "go-guide.md")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte("本地 Go 测试纪律：先写复现测试。"), 0o644); err != nil {
		t.Fatal(err)
	}

	lead := compatScript(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"local-int"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := compatScript(t, bin, "worker", `echo x > f.txt && git add f.txt && git commit -qm worker`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := compatScript(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})

	// The Runner's local configuration: models.specialists with a local
	// prompt and a local skill file path, plus the role binding.
	models := p.Models{
		Lead: lead, Worker: worker, Reviewer: reviewer,
		MaxWorkers: 2, TimeoutSeconds: 90,
		Specialists: []p.Specialist{{
			ID: "local-int", Name: "Local Integrator",
			Prompt: "LOCAL-SPECIALIST-DISCIPLINE",
			Skills: []string{skillFile},
		}},
		Bindings: map[string]string{"worker": "local-int"},
	}

	// The old protocol shape on the wire: encode the job, then strip the
	// new identity_snapshot key if the encoder ever added it.
	job := p.Job{
		LocalRepo: repo,
		Claim:     "compatclaim0000000000000000000000000000000000000000",
		Project:   p.Project{Name: "compat", Kind: "local", Path: repo, Base: "main"},
		Issue:     p.Issue{ID: "C-1", Title: "compat", Body: "goal"},
		Branch:    "clickvibe/compat1090",
		Base:      base,
		Digest:    "compat-digest-1",
	}
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	delete(obj, "identity_snapshot")
	oldWire, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(oldWire), "identity_snapshot") {
		t.Fatalf("old wire form must not carry identity_snapshot: %s", oldWire)
	}
	f := newCompatOldServer(t, repo, base, oldWire)

	// The new Runner claims through its real client over real HTTP.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rt := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(rt, 0o700); err != nil {
		t.Fatal(err)
	}
	claimClient := NewClient(f.srv.URL, compatToken, "", filepath.Join(rt, "claimer"))
	got, err := claimClient.Claim(ctx, p.ClaimWork, true)
	if err != nil {
		t.Fatalf("claim over old server: %v", err)
	}
	if got.Claim == "" {
		t.Fatal("empty claim")
	}
	if got.IdentitySnapshot != nil {
		t.Fatalf("old server job must decode with no snapshot: %+v", got.IdentitySnapshot)
	}

	done := make(chan error, 1)
	go func() {
		done <- Execute(ctx, Config{Server: f.srv.URL, Runtime: rt, Models: models}, compatToken, got, team.Dispatch)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Execute on old server: %v", err)
		}
	case <-time.After(4 * time.Minute):
		cancel()
		t.Fatal("Execute did not finish in time")
	}

	// The old Server received the ready delivery.
	if len(f.results) == 0 || f.results[len(f.results)-1].Status != "ready" {
		t.Fatalf("old server results: %+v", f.results)
	}

	// The worker actually ran the local specialist guidance and the local
	// skill file body — the fallback is real, not nominal.
	wIn := compatReadInput(t, bin, "worker", "1")
	for _, want := range []string{
		"## Specialist Guidance: Local Integrator",
		"LOCAL-SPECIALIST-DISCIPLINE",
		"### Skill: go-guide.md",
		"本地 Go 测试纪律：先写复现测试。",
	} {
		if !strings.Contains(wIn, want) {
			t.Fatalf("worker prompt missing %q\n%s", want, wIn)
		}
	}
	// The Lead saw the local specialist under # Specialists.
	lIn := compatReadInput(t, bin, "lead", "1")
	if !strings.Contains(lIn, "# Specialists") || !strings.Contains(lIn, "local-int (Local Integrator)") {
		t.Fatalf("lead prompt missing local specialists\n%s", lIn)
	}
}
