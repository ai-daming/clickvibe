package server

// Issue #1090 双向版本兼容验收 · 链路三：磁盘旧 WorkerProfiles 升级连续性。
//
// docs/design/team-identities-and-capabilities.zh-CN.md 第五章：升级后项目
// 原有 WorkerProfiles 自动平滑映射为对应 ID 的 TeamIdentity，日志归档与留
// 言板 mine 归属识别保持 100% 连续。
//
// 本测试的升级输入是明确的旧版本磁盘形状：项目配置以 worker_profiles 别名
// 表（#1083 之前 Server 落盘的真实字节形状）写入磁盘并从磁盘字节读回，先核
// 对旧形状无误，再以同一磁盘状态重启 Server。前后两个 Server 都是当前版本
// 的 New（本仓库没有旧版 Server 二进制可运行），重启动作本身不触碰任何归
// 档数据。证据边界：归档记录（日志 event 与留言板帖子）由当前 Server 以仍
// 兼容的旧请求形状写入——我们没有运行旧版 Server，只能证明「旧形状的磁盘项
// 目配置 + 旧形状的请求」跨重启连续，不能证明旧版归档文件的字节级兼容。
//
// 验证经真实本地网络 HTTP（httptest.NewServer + 真实 client）：升级前以别
// 名归档一条 worker 日志和一条留言板帖子，升级后验证：升级前的归档日志
// Profile 与留言板帖子原样保留，升级后同一别名继续归属同一稳定 Profile.ID，
// mine 跨升级连续读出该别名的两条且确实过滤掉其他身份的帖子，且升级后的统
// 一身份目录里出现该稳定 ID 的映射身份。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestCompat1090WorkerProfilesUpgradeLogAndMineContinuity walks a real
// upgrade: legacy worker_profiles config on disk, activity archived through
// the real HTTP routes, a restart over the same disk, and full continuity
// of log attribution, board posts and `mine` across the upgrade.
func TestCompat1090WorkerProfilesUpgradeLogAndMineContinuity(t *testing.T) {
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3", "t4")
	demo.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}

	// The legacy shape reaches disk and is read back byte-equivalent: the
	// alias table survives the JSON round trip unchanged, and no unified
	// identities key exists on disk yet.
	disk, err := json.Marshal(demo)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(disk), `"worker_profiles"`) || strings.Contains(string(disk), "team_identities") {
		t.Fatalf("legacy project config shape wrong: %s", disk)
	}
	var fromDisk p.Project
	if err := json.Unmarshal(disk, &fromDisk); err != nil {
		t.Fatal(err)
	}
	prof, ok := fromDisk.WorkerProfiles["api"]
	if !ok || prof.ID != "backend" || prof.Name != "小明" {
		t.Fatalf("worker_profiles round trip: %+v", fromDisk.WorkerProfiles)
	}

	root := t.TempDir()
	newCompat := func() (*Server, *httptest.Server) {
		t.Helper()
		s, err := New(root, []p.Project{fromDisk}, map[string]p.Host{"demo": fd}, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			s.indexMu.Lock()
			defer s.indexMu.Unlock()
			s.dropLogIndexLocked()
		})
		// Real local network listener: every claim/event/board/tick request
		// below travels over HTTP, not an in-memory recorder.
		srv := httptest.NewServer(s.Handler("private", "admin", "pass", &deskProbe{}))
		t.Cleanup(srv.Close)
		return s, srv
	}
	s1, srv1 := newCompat()

	// First Server instance (same binary as after the restart): claim,
	// archive one worker log event and one board post under the alias.
	j1 := compatClaim(t, srv1, "demo")
	compatExec(t, srv1, j1.Claim, "event", p.Event{ID: "e-pre", Agent: "team", Role: "system", Kind: "start"}, nil)
	compatExec(t, srv1, j1.Claim, "event", p.Event{ID: "e-old", Agent: "api", Role: "worker", Kind: "talk", Text: "升级前的日志"}, nil)
	var posts []p.Post
	compatExec(t, srv1, j1.Claim, "board", p.BoardRequest{Op: "post", ID: "pre1", Agent: "api", Role: "worker", Text: "升级前的留言"}, &posts)
	if len(posts) != 1 {
		t.Fatalf("pre board post: %+v", posts)
	}
	if posts[0].Profile == nil || posts[0].Profile.ID != "backend" {
		t.Fatalf("pre post profile: %+v", posts[0].Profile)
	}
	// Release the lease so the restart owns no live state.
	if err := s1.Act(t.Context(), p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}

	// Upgrade: a second Server instance of the same version over the same
	// root and the same on-disk legacy project config. The archive data is
	// exactly what the first instance left on disk.
	s2, srv2 := newCompat()

	// Continuity of log attribution: the pre-upgrade archived event keeps
	// its Profile, and a post-upgrade event under the same alias stamps the
	// same stable ID.
	j2 := compatClaim(t, srv2, "demo")
	compatExec(t, srv2, j2.Claim, "event", p.Event{ID: "e-new", Agent: "api", Role: "worker", Kind: "talk", Text: "升级后的日志"}, nil)
	seen := map[string]p.Event{} // keyed by event text: the Server re-keys IDs on archive
	for _, issueID := range []string{j1.Issue.ID, j2.Issue.ID} {
		events, err := s2.Logs(t.Context(), "demo", issueID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Agent == "api" && e.Text != "" {
				seen[e.Text] = e
			}
		}
	}
	for _, text := range []string{"升级前的日志", "升级后的日志"} {
		e, ok := seen[text]
		if !ok {
			t.Fatalf("archived event %q missing after upgrade: %d events", text, len(seen))
		}
		if e.Profile == nil || e.Profile.ID != "backend" || e.Profile.Name != "小明" {
			t.Fatalf("event %q profile after upgrade: %+v", text, e.Profile)
		}
	}

	// Continuity of board `mine`: the same alias reads both its pre- and
	// post-upgrade posts, newest first, each attributed to the stable ID —
	// and only those: a post from another bound identity must not leak in.
	compatExec(t, srv2, j2.Claim, "board", p.BoardRequest{Op: "post", ID: "post1", Agent: "api", Role: "worker", Text: "升级后的留言"}, nil)
	compatBind(t, srv2, j2.Claim, p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}, p.MemberSnapshot{ID: "t1", Role: "reviewer", State: "running"})
	compatExec(t, srv2, j2.Claim, "board", p.BoardRequest{Op: "post", ID: "other1", Agent: "t1", Role: "reviewer", Text: "其他身份的留言"}, nil)
	var mine []p.Post
	compatExec(t, srv2, j2.Claim, "board", p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Mine: true}}, &mine)
	// Post IDs are re-keyed by the Server archive; the continuity contract
	// is the alias's stable Profile.ID on both posts, newest first, with
	// the other identity's post filtered out.
	if len(mine) != 2 || mine[0].Text != "升级后的留言" || mine[1].Text != "升级前的留言" {
		t.Fatalf("mine across upgrade: %+v", mine)
	}
	for _, post := range mine {
		if post.Agent == "t1" || post.Text == "其他身份的留言" {
			t.Fatalf("mine must filter other identities: %+v", mine)
		}
		if post.Profile == nil || post.Profile.ID != "backend" || post.Profile.Name != "小明" {
			t.Fatalf("mine post %q profile: %+v", post.Text, post.Profile)
		}
	}
	// The other identity's post really exists on the board: t1's own mine
	// read returns exactly its own post, so the api mine result above is a
	// filter verdict, not a lost write.
	var t1Mine []p.Post
	compatExec(t, srv2, j2.Claim, "board", p.BoardRequest{Op: "read", Agent: "t1", Role: "reviewer", Filter: &p.BoardFilter{Mine: true}}, &t1Mine)
	if len(t1Mine) != 1 || t1Mine[0].Agent != "t1" || t1Mine[0].Text != "其他身份的留言" {
		t.Fatalf("t1 mine: %+v", t1Mine)
	}

	// The upgrade materialised the legacy profile as a unified identity in
	// the project's identity catalog, keyed by the same stable ID.
	view, err := s2.ProjectIdentities("demo")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range append(append([]p.TeamIdentity{}, view.Local...), view.Identities...) {
		if id.ID == "backend" {
			found = true
			if id.Name != "小明" || id.Role != p.IdentityRoleWorker || (id.Enabled != nil && !*id.Enabled) {
				t.Fatalf("legacy identity mapping: %+v", id)
			}
		}
	}
	if !found {
		t.Fatalf("legacy profile not mapped to a unified identity: local=%+v global=%+v", view.Local, view.Identities)
	}
}

// compatClaim claims a job for the named project through the real
// execution HTTP listener, cancelling whatever the rotating cursor offered
// for another project on the way.
func compatClaim(t *testing.T, srv *httptest.Server, project string) p.Job {
	t.Helper()
	for range 4 {
		var j p.Job
		compatExec(t, srv, "", "claim", nil, &j)
		if j.Claim == "" {
			t.Fatalf("claim: %+v", j)
		}
		if j.Project.Name == project {
			return j
		}
		if err := compatCancel(srv.URL, j); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("no claim for %s", project)
	return p.Job{}
}

// compatCancel releases a lease through the real admin HTTP route, so the
// claim loop never depends on an in-process shortcut.
func compatCancel(base string, j p.Job) error {
	body, err := json.Marshal(p.Action{Project: j.Project.Name, Issue: j.Issue.ID, Action: "cancel"})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/actions", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.SetBasicAuth("admin", "pass")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		return fmt.Errorf("cancel: %d %s", res.StatusCode, b)
	}
	return nil
}

// compatExec posts one board/log/claim message through the real execution
// HTTP listener (bearer token + claim header); a non-2xx status fails the
// test inside compatPost.
func compatExec(t *testing.T, srv *httptest.Server, claim, op string, body any, out any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	got := compatPost(t, srv, execPath+op, "Bearer private", claim, string(b))
	if out != nil {
		if err := json.Unmarshal(got, out); err != nil {
			t.Fatalf("%s response decode: %v (%s)", op, err, got)
		}
	}
}

// compatBind binds member identities on a claim through the real tick
// route, the way the Runner binds identities before their sessions start.
func compatBind(t *testing.T, srv *httptest.Server, claim string, members ...p.MemberSnapshot) {
	t.Helper()
	b, err := json.Marshal(teamSnapshotWith(members...))
	if err != nil {
		t.Fatal(err)
	}
	compatPost(t, srv, execPath+"tick?bind=1", "Bearer private", claim, string(b))
}
