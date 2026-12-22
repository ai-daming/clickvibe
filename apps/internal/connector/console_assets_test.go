package connector

import (
	"html"
	"net/http"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
)

// The console page is split into embedded assets by responsibility. The
// served page must reference them so the loading mechanism is real, and the
// assets must carry the console's cache and sniffing contract.
func TestConsoleAssetsServed(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	for _, tc := range []struct{ path, ct string }{
		{"/console.css", "text/css"},
		{"/console.js", "text/javascript"},
		{"/snapshot.js", "text/javascript"},
		{"/collaboration.js", "text/javascript"},
		{"/status.js", "text/javascript"},
		{"/storage.js", "text/javascript"},
		{"/depgraph.js", "text/javascript"},
	} {
		res, body := c.do("GET", tc.path, "", "", "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, tc.ct) {
			t.Fatalf("%s: content type %q, want %s", tc.path, ct, tc.ct)
		}
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: the console hot-upgrades, assets must not be cached", tc.path)
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing nosniff", tc.path)
		}
		// 运行快照是全局运行态与单工单协作共用的只读渲染：契约校验与
		// 渲染只写一次，永远经 textContent，不得出现任何字符串拼 HTML 的路径。
		if tc.path == "/snapshot.js" {
			s := string(body)
			if !strings.Contains(s, "CV.snapshot") {
				t.Fatal("snapshot view must publish the shared CV.snapshot entry")
			}
			if !strings.Contains(s, "used_seconds") || !strings.Contains(s, "tool_active") {
				t.Fatal("snapshot view must render the frozen TeamSnapshot contract")
			}
			for _, forbidden := range []string{"POST", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "fetch("} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("snapshot view must never write HTML from strings or fetch: contains %q", forbidden)
				}
			}
		}
		if tc.path == "/storage.js" {
			s := string(body)
			if !strings.Contains(s, "/api/storage") {
				t.Fatal("storage view must query /api/storage")
			}
			if !strings.Contains(s, "alertline") {
				t.Fatal("storage alerts must render in the visible alertline class, never the hidden banner class")
			}
			for _, forbidden := range []string{"POST", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("storage view must never write HTML from strings: contains %q", forbidden)
				}
			}
		}
		if tc.path == "/collaboration.js" {
			s := string(body)
			if !strings.Contains(s, "/api/logs/collaboration") {
				t.Fatal("collaboration view must query /api/logs/collaboration")
			}
			if !strings.Contains(s, "/api/events/stream") {
				t.Fatal("collaboration view must subscribe to /api/events/stream for in-flight issues")
			}
			for _, forbidden := range []string{"POST", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("collaboration view must never write or build HTML from strings: contains %q", forbidden)
				}
			}
		}
		// 运行态是独立只读入口：脚本必须只读 /api/status、以 no-store 发起，
		// 并且永远经 textContent 渲染，不得出现任何字符串拼 HTML 的路径。
		if tc.path == "/status.js" {
			s := string(body)
			if !strings.Contains(s, "/api/status") {
				t.Fatal("status view must read GET /api/status")
			}
			if !strings.Contains(s, "no-store") {
				t.Fatal("status view must fetch with cache no-store")
			}
			for _, forbidden := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("status view must never write HTML from strings: contains %q", forbidden)
				}
			}
		}
		if tc.path == "/console.js" {
			s := string(body)
			if !strings.Contains(s, "/api/board-reads") {
				t.Fatal("console view must query the board-read observation endpoints")
			}
			for _, forbidden := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("console view must never write HTML from strings: contains %q", forbidden)
				}
			}
		}
		if tc.path == "/depgraph.js" {
			s := string(body)
			if !strings.Contains(s, "CV.depgraph") {
				t.Fatal("depgraph view must publish CV.depgraph")
			}
			for _, forbidden := range []string{"POST", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "fetch("} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("depgraph view must never write HTML from strings or fetch: contains %q", forbidden)
				}
			}
		}
		if len(body) == 0 {
			t.Fatalf("%s: empty asset", tc.path)
		}
	}
	// Assets are only reachable by GET; a write verb must not touch them.
	res, _ := c.do("POST", "/console.js", "application/json", "{}", "")
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("console assets must refuse non-GET, got %d", res.StatusCode)
	}

	res, html := c.do("GET", "/", "", "", "")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if !strings.Contains(string(html), "ClickVibe 控制台") {
		t.Fatal("console title missing")
	}
	// #597：页面头部副标题必须列出「存储与回收」标签页。
	if !strings.Contains(string(html), "需求讨论 · 工单 · 留言板 · 日志 · 运行态 · 存储与回收") {
		t.Fatal("console subtitle must list 存储与回收")
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content type %q", ct)
	}
	// Parent keeps /api/v1/exec/: intake must not route it.
	res, _ = c.do("GET", "/api/v1/exec/tasks", "", "", "")
	if res.StatusCode != 404 {
		t.Fatalf("exec path must 404, got %d", res.StatusCode)
	}

	for _, ref := range []string{`/console.css`, `/console.js`, `/depgraph.js`, `/snapshot.js`, `/collaboration.js`, `/status.js`, `/storage.js`} {
		if !strings.Contains(string(html), ref) {
			t.Fatalf("served page must reference %s so the split is real", ref)
		}
	}
	// The discussion flow, the detail container and the logs jump entry keep
	// their IDs: the real-browser acceptance drives these selectors.
	for _, id := range []string{"discussion-form", "discussion-messages", "discussion-send",
		"item-detail", "logs-project", "logs-issue", "logs-collab"} {
		if !strings.Contains(string(html), `id="`+id+`"`) {
			t.Fatalf(`served page must keep id="%s"`, id)
		}
	}
	// 日志页的组合查询条件（含 kind/agent/session/since/limit）与导出链接
	// 也必须留在页面里：前端行为测试与真实浏览器验收都驱动这些选择器。
	for _, id := range []string{"logs-kind", "logs-agent", "logs-session", "logs-since",
		"logs-limit", "logs-search", "logs-export"} {
		if !strings.Contains(string(html), `id="`+id+`"`) {
			t.Fatalf(`served page must keep id=%q`, id)
		}
	}
	// 留言板「谁看过」与阅读记录导出入口：#699 前端行为测试驱动这些选择器。
	for _, id := range []string{"board-q", "board-search", "board-export", "board-banner", "board-list"} {
		if !strings.Contains(string(html), `id="`+id+`"`) {
			t.Fatalf(`served page must keep id="%s"`, id)
		}
	}
	if !strings.Contains(string(html), `id="board-export" href="/api/board-reads/export"`) ||
		!strings.Contains(string(html), `download`) {
		t.Fatal("served page must link the board-read NDJSON export as a download")
	}
	// 运行态的标签页、区块与全部挂载点必须留在页面里。
	for _, id := range []string{"tab-status", "sec-status", "status-body", "status-banner", "status-meta", "status-refresh", "tab-storage", "sec-storage", "storage-body", "storage-banner", "storage-meta", "storage-refresh"} {
		if !strings.Contains(string(html), `id="`+id+`"`) {
			t.Fatalf(`served page must keep id="%s"`, id)
		}
	}
}

// The console footer shows the deployed build version injected at build time
// (Issue #648): the served page must carry the buildinfo value and never the
// raw placeholder. A git tag may legally contain HTML-special characters
// (`<`, `>`, `&`, quotes), so the version must be rendered as escaped plain
// text, never as raw markup.
func TestConsoleFooterShowsDeployedVersion(t *testing.T) {
	orig := buildinfo.Version
	buildinfo.Version = "v9.9.9-rc.1<&>\"'&src=x"
	t.Cleanup(func() { buildinfo.Version = orig })
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	res, body := c.do("GET", "/", "", "", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("console: status %d", res.StatusCode)
	}
	s := string(body)
	if strings.Contains(s, versionPlaceholder) {
		t.Fatal("served console must not contain the raw version placeholder")
	}
	if strings.Contains(s, buildinfo.Version) {
		t.Fatal("served console must not embed the raw version value as HTML")
	}
	want := `id="cv-version">` + html.EscapeString(buildinfo.Version)
	if !strings.Contains(s, want) {
		t.Fatalf("footer must show the escaped version text %q", want)
	}
}
