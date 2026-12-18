package team

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// runCmd executes argv in dir with the stdin payload. CV_* and CLICKVIBE_*
// environment variables are stripped so no project credential leaks into a
// model or git subprocess. On timeout the whole process group is killed
// (Setpgid plus a Cancel that signals -pgid), so descendants die too.
// Errors are bounded and redacted: the raw argv is never included.
func runCmd(ctx context.Context, argv []string, dir, stdin string) (string, error) {
	return runCommand(ctx, argv, dir, stdin, nil)
}
func runCommand(ctx context.Context, argv []string, dir, stdin string, env []string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", fmt.Errorf("empty argv")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(scrubEnv(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		cause := oneLine(err.Error())
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			cause = oneLine(string(ee.Stderr))
		}
		return string(out), fmt.Errorf("%s: %s", filepath.Base(argv[0]), redactSecrets(cause))
	}
	return string(out), nil
}

// secretPattern matches credential-shaped values in arbitrary stderr, e.g.
// `Bearer <tok>`, `token: abc123`, `password=xyz`.
var secretPattern = regexp.MustCompile(`(?i)\b(bearer|token|password|passwd|secret|api[_-]?key)\b[":= ]*[A-Za-z0-9._~+/=-]{4,}`)

// redactSecrets replaces credential-shaped strings and the values of CV_* and
// CLICKVIBE_* environment variables with [redacted], so a leaked credential
// never survives in a bounded, one-line failure cause.
func redactSecrets(s string) string {
	s = secretPattern.ReplaceAllString(s, "$1 [redacted]")
	for _, kv := range os.Environ() {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		k, v := kv[:i], kv[i+1:]
		if (strings.HasPrefix(k, "CV_") || strings.HasPrefix(k, "CLICKVIBE_")) && v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

// gitIsAncestor reports whether a is an ancestor of (or equal to) b.
func gitIsAncestor(ctx context.Context, repo, a, b string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "merge-base", "--is-ancestor", a, b)
	cmd.Env = scrubEnv()
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// revParse resolves a ref to a SHA, or "" when it does not exist.
func revParse(ctx context.Context, repo, ref string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "-q", "--verify", ref)
	cmd.Env = scrubEnv()
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func scrubEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		k := kv[:i]
		if strings.HasPrefix(k, "CV_") || strings.HasPrefix(k, "CLICKVIBE_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
	return bound(s)
}

func bound(s string) string {
	if len(s) > textBound {
		return s[:textBound] + "…[truncated]"
	}
	return s
}

func hexID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func (t *team) roleOf(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := t.members[id]; m != nil {
		return m.role
	}
	return "?"
}

// ---- logging ----

func (t *team) logf(ctx context.Context, agent, role, kind, to, text string) error {
	t.mu.Lock()
	t.evSeq++
	ev := protocol.Event{
		ID:    fmt.Sprintf("ev-%s-%04d", hexID(4), t.evSeq),
		Time:  time.Now().UTC().Format(time.RFC3339Nano),
		Agent: agent, Role: role, Kind: kind, To: to, Text: text,
	}
	t.mu.Unlock()
	err := t.sink.Log(ctx, ev)
	if err != nil {
		t.mu.Lock()
		if t.logErr == nil {
			t.logErr = err
		}
		t.mu.Unlock()
	}
	return err
}

func (t *team) firstLogErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.logErr
}

// logModel logs a full model input or output. The text is never truncated;
// oversized payloads are split into bounded chunks so a single event stays
// well under the 16 MiB transport limit.
func (t *team) logModel(ctx context.Context, agent, role, kind, text string) error {
	if len(text) <= modelLogChunk {
		return t.logf(ctx, agent, role, kind, "", text)
	}
	parts := (len(text) + modelLogChunk - 1) / modelLogChunk
	for i := 0; i < parts; i++ {
		end := (i + 1) * modelLogChunk
		if end > len(text) {
			end = len(text)
		}
		to := fmt.Sprintf("part %d/%d", i+1, parts)
		if err := t.logf(ctx, agent, role, kind, to, text[i*modelLogChunk:end]); err != nil {
			return err
		}
	}
	return nil
}

func (t *team) failf(ctx context.Context, agent, format string, args ...any) error {
	cause := oneLine(fmt.Sprintf(format, args...))
	if err := t.logf(ctx, agent, t.roleOf(agent), "failure", "", cause); err != nil {
		return err
	}
	return fmt.Errorf("team %s phase: %s", agent, cause)
}

// ---- per-member bounded context ----

func (t *team) hist(m *member) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(m.hist))
	copy(out, m.hist)
	return out
}

func (t *team) remember(m *member, line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	m.hist = append(m.hist, oneLine(line))
	if len(m.hist) > histCap {
		m.hist = m.hist[len(m.hist)-histCap:]
	}
}

// note queues a system note for the member's next model turn.
func (t *team) note(id, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t.logf(ctx, "system", "system", "note", id, oneLine(text))
	t.mu.Lock()
	t.inbox[id] = append(t.inbox[id], msg{From: "system", Text: text})
	t.mu.Unlock()
}

func (t *team) drain(id string) []msg {
	t.mu.Lock()
	defer t.mu.Unlock()
	in := t.inbox[id]
	t.inbox[id] = nil
	return in
}

func (t *team) record(r *workResult) {
	t.mu.Lock()
	copyResult := *r
	t.res[r.id] = &copyResult
	t.mu.Unlock()
}

// flushInboxes logs any message left unanswered when the team finishes, so no
// cross-team message silently disappears.
func (t *team) flushInboxes(ctx context.Context) {
	t.mu.Lock()
	pending := t.inbox
	t.inbox = map[string][]msg{}
	t.mu.Unlock()
	for id, ms := range pending {
		for _, m := range ms {
			t.logf(ctx, "system", "system", "undelivered", id, oneLine(m.From+": "+m.Text))
		}
	}
}

// ---- git helpers ----

func (t *team) worktree(ctx context.Context, at, name string) (string, error) {
	wt := filepath.Join(t.dir, "wt", name+"-"+hexID(3))
	if _, err := runCmd(ctx, []string{"git", "-C", t.repo, "worktree", "add", "--detach", wt, at}, t.dir, ""); err != nil {
		return "", fmt.Errorf("phase worktree-add: %v", err)
	}
	t.mu.Lock()
	t.wts = append(t.wts, wt)
	t.mu.Unlock()
	return wt, nil
}

// cleanup removes only the worktrees this team created. It never prunes, so
// unrelated worktree administration in a shared repository is untouched.
func (t *team) cleanup(ctx context.Context) {
	t.mu.Lock()
	wts := t.wts
	t.wts = nil
	t.mu.Unlock()
	for _, wt := range wts {
		runCmd(ctx, []string{"git", "-C", t.repo, "worktree", "remove", "--force", wt}, t.dir, "")
	}
}

// captureCommits stages all changes in the worker worktree (including
// uncommitted ones), commits them if any, and returns the new commits oldest
// first. Every returned commit is a descendant of base. No network, no
// checkout of other branches.
func captureCommits(ctx context.Context, repo, wt, base, id string) ([]string, error) {
	ident := []string{"-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local"}
	if _, err := runCmd(ctx, append(append([]string{"git", "-C", wt}, ident...), "add", "-A"), wt, ""); err != nil {
		return nil, fmt.Errorf("phase stage: %v", err)
	}
	st, err := runCmd(ctx, []string{"git", "-C", wt, "status", "--porcelain"}, wt, "")
	if err != nil {
		return nil, fmt.Errorf("phase status: %v", err)
	}
	if strings.TrimSpace(st) != "" {
		if _, err := runCmd(ctx, append(append([]string{"git", "-C", wt}, ident...), "commit", "-qm", "task: "+id), wt, ""); err != nil {
			return nil, fmt.Errorf("phase commit: %v", err)
		}
	}
	out, err := runCmd(ctx, []string{"git", "-C", wt, "rev-list", "--reverse", base + "..HEAD"}, wt, "")
	if err != nil {
		return nil, fmt.Errorf("phase rev-list: %v", err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		head, e := runCmd(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"}, wt, "")
		if e != nil {
			return nil, fmt.Errorf("phase head: %v", e)
		}
		if h := strings.TrimSpace(head); h != base {
			return nil, fmt.Errorf("phase ancestry: head %s is not on base %s", short(h), short(base))
		}
	}
	return fields, nil
}

// integrate cherry-picks the commits onto a detached base in a throwaway
// worktree and returns the candidate SHA. Any conflict is a bounded failure.
func integrate(ctx context.Context, repo, dir, base string, commits []string) (string, error) {
	wt := filepath.Join(dir, "integrate-"+hexID(3))
	if _, err := runCmd(ctx, []string{"git", "-C", repo, "worktree", "add", "--detach", wt, base}, dir, ""); err != nil {
		return "", fmt.Errorf("phase integrate-worktree: %v", err)
	}
	defer runCmd(ctx, []string{"git", "-C", repo, "worktree", "remove", "--force", wt}, dir, "")
	for _, c := range commits {
		if _, err := runCmd(ctx, []string{"git", "-C", wt, "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "cherry-pick", c}, wt, ""); err != nil {
			return "", fmt.Errorf("phase integrate: cherry-pick %s conflicted: %v", short(c), err)
		}
	}
	out, err := runCmd(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"}, wt, "")
	if err != nil {
		return "", fmt.Errorf("phase integrate-head: %v", err)
	}
	return strings.TrimSpace(out), nil
}

func (t *team) checks(ctx context.Context, wt string) error {
	for i, argv := range t.job.Project.Checks {
		names := make([]string, len(argv))
		for j, a := range argv {
			names[j] = filepath.Base(a)
		}
		desc := strings.Join(names, " ")
		timeout := defTimeout
		if t.models.TimeoutSeconds > 0 {
			timeout = time.Duration(t.models.TimeoutSeconds) * time.Second
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		_, err := runCmd(cctx, argv, wt, "")
		cancel()
		if err != nil {
			t.logf(ctx, "team", "system", "check", "", oneLine(fmt.Sprintf("check %d (%s) failed: %v", i, desc, err)))
			return fmt.Errorf("check %d: %v", i, err)
		}
		t.logf(ctx, "team", "system", "check", "", fmt.Sprintf("check %d (%s) passed", i, desc))
	}
	return nil
}

// verifyCandidate asserts the reviewed worktree is still clean and pinned to
// the candidate SHA.
func (t *team) verifyCandidate(wt, cand string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := runCmd(ctx, []string{"git", "-C", wt, "status", "--porcelain"}, wt, "")
	if err != nil {
		return err
	}
	if strings.TrimSpace(st) != "" {
		return fmt.Errorf("worktree dirty: %s", oneLine(st))
	}
	head, err := runCmd(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"}, wt, "")
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) != cand {
		return fmt.Errorf("head moved from %s to %s", short(cand), short(strings.TrimSpace(head)))
	}
	return nil
}

// publish performs a compare-and-swap update-ref of the stable branch to the
// candidate. The expected old value — captured at startup, "" when absent —
// is always passed, so an unexpected concurrent change is never overwritten.
func (t *team) publish(ctx context.Context, base, cand, summary string) (protocol.Result, error) {
	name := t.branch
	for _, p := range t.job.Project.ProtectedBranches {
		if p == name {
			return protocol.Result{}, fmt.Errorf("team publish: refusing protected branch %s", name)
		}
	}
	if name == t.job.Project.Base {
		return protocol.Result{}, fmt.Errorf("team publish: refusing base branch %s", name)
	}
	argv := []string{"git", "-C", t.repo, "update-ref", "refs/heads/" + name, cand, t.oldRef}
	if _, err := runCmd(ctx, argv, t.dir, ""); err != nil {
		return protocol.Result{}, fmt.Errorf("team publish phase update-ref: %v", err)
	}
	got, err := revParse(ctx, t.repo, "refs/heads/"+name)
	if err != nil || got != cand {
		return protocol.Result{}, fmt.Errorf("team publish verify: branch %s is %s not %s", name, short(got), short(cand))
	}
	// Actual evidence: changed files and the real check outcomes.
	diff, err := runCmd(ctx, []string{"git", "-C", t.repo, "diff", "--name-only", base + ".." + cand}, t.dir, "")
	if err != nil {
		return protocol.Result{}, fmt.Errorf("team publish evidence diff: %v", err)
	}
	files := strings.Fields(diff)
	res := protocol.Result{
		Status: "ready", Summary: summary, Head: cand, Spec: t.spec,
		Review: protocol.Review{Decision: "approve", Message: summary, Head: cand, Base: t.job.Base, Digest: t.job.Digest},
	}
	var ev []string
	for _, id := range t.order {
		if r := t.result(id); r != nil && r.err == nil {
			ev = append(ev, id+": "+r.summary)
		}
	}
	ev = append(ev, "reviewer: "+summary, "candidate "+cand, "changed files: "+strings.Join(files, ", "))
	if len(t.job.Project.Checks) == 0 {
		ev = append(ev, "checks: none configured")
	} else {
		for i := range t.job.Project.Checks {
			ev = append(ev, fmt.Sprintf("check %d passed", i))
		}
	}
	res.Evidence = strings.Join(ev, "\n")
	if err := t.logf(ctx, "team", "system", "publish", "", name+" -> "+cand); err != nil {
		return protocol.Result{}, err
	}
	return res, nil
}
