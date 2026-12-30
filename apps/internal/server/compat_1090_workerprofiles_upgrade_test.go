package server

// Issue #1090 双向版本兼容验收 · 链路三：磁盘旧 WorkerProfiles 升级连续性。
//
// docs/design/team-identities-and-capabilities.zh-CN.md 第五章：升级后项目
// 原有 WorkerProfiles 自动平滑映射为对应 ID 的 TeamIdentity，日志归档与留
// 言板 mine 归属识别保持 100% 连续。
//
// 本测试把旧 WorkerProfiles 以真实的磁盘形状（worker_profiles 别名表）存进
// 项目配置并从磁盘字节读回，先以旧 Server 归档一条 worker 日志和一条留言
// 板帖子，再以同一磁盘状态重启 Server（升级动作本身不触碰任何归档数据），
// 之后验证：升级前的归档日志 Profile 与留言板帖子原样保留，升级后同一别名
// 继续归属同一稳定 Profile.ID，mine 跨升级连续读出两条，且升级后的统一身
// 份目录里出现该稳定 ID 的映射身份。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestCompat1090WorkerProfilesUpgradeLogAndMineContinuity walks a real
// upgrade: legacy worker_profiles config on disk, activity archived by the
// old process, a restart over the same disk, and full continuity of log
// attribution, board posts and `mine` across the upgrade.
func TestCompat1090WorkerProfilesUpgradeLogAndMineContinuity(t *testing.T) {
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3", "t4")
	demo.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}

	// The legacy shape reaches disk and is read back byte-equivalent: the
	// alias table survives the JSON round trip unchanged.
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
	newCompat := func() (*Server, http.Handler) {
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
		return s, s.Handler("private", "admin", "pass", &deskProbe{})
	}
	s1, h1 := newCompat()

	// Old process: claim, archive one worker log event and one board post
	// under the alias.
	j1 := legacyClaim(t, h1, s1, "demo")
	if code := legacyHTTP(t, h1, j1.Claim, "event", p.Event{ID: "e-pre", Agent: "team", Role: "system", Kind: "start"}, nil); code != http.StatusOK {
		t.Fatalf("pre start event: %d", code)
	}
	if code := legacyHTTP(t, h1, j1.Claim, "event", p.Event{ID: "e-old", Agent: "api", Role: "worker", Kind: "talk", Text: "升级前的日志"}, nil); code != http.StatusOK {
		t.Fatalf("pre worker event: %d", code)
	}
	var posts []p.Post
	if code := legacyHTTP(t, h1, j1.Claim, "board", p.BoardRequest{Op: "post", ID: "pre1", Agent: "api", Role: "worker", Text: "升级前的留言"}, &posts); code != http.StatusOK || len(posts) != 1 {
		t.Fatalf("pre board post: %d %+v", code, posts)
	}
	if posts[0].Profile == nil || posts[0].Profile.ID != "backend" {
		t.Fatalf("pre post profile: %+v", posts[0].Profile)
	}
	// Release the lease so the restart owns no live state.
	if err := s1.Act(t.Context(), p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}

	// Upgrade: a new Server process over the same root and the same on-disk
	// project config. The archive data is exactly what the old process left.
	s2, h2 := newCompat()

	// Continuity of log attribution: the pre-upgrade archived event keeps
	// its Profile, and a post-upgrade event under the same alias stamps the
	// same stable ID.
	j2 := legacyClaim(t, h2, s2, "demo")
	if code := legacyHTTP(t, h2, j2.Claim, "event", p.Event{ID: "e-new", Agent: "api", Role: "worker", Kind: "talk", Text: "升级后的日志"}, nil); code != http.StatusOK {
		t.Fatalf("post worker event: %d", code)
	}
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
	// post-upgrade posts, newest first, each attributed to the stable ID.
	if code := legacyHTTP(t, h2, j2.Claim, "board", p.BoardRequest{Op: "post", ID: "post1", Agent: "api", Role: "worker", Text: "升级后的留言"}, nil); code != http.StatusOK {
		t.Fatalf("post board post: %d", code)
	}
	legacyRegister(t, h2, j2.Claim, p.MemberSnapshot{ID: "api", Role: "worker", State: "running"})
	var mine []p.Post
	if code := legacyHTTP(t, h2, j2.Claim, "board", p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Mine: true}}, &mine); code != http.StatusOK {
		t.Fatalf("mine read: %d", code)
	}
	// Post IDs are re-keyed by the Server archive; the continuity contract
	// is the alias's stable Profile.ID on both posts, newest first.
	if len(mine) != 2 || mine[0].Text != "升级后的留言" || mine[1].Text != "升级前的留言" {
		t.Fatalf("mine across upgrade: %+v", mine)
	}
	for _, post := range mine {
		if post.Profile == nil || post.Profile.ID != "backend" || post.Profile.Name != "小明" {
			t.Fatalf("mine post %q profile: %+v", post.Text, post.Profile)
		}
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
