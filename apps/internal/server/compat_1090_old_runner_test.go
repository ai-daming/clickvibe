package server

// Issue #1090 双向版本兼容验收 · 链路二：旧 Runner × 新 Server。
//
// docs/design/team-identities-and-capabilities.zh-CN.md 第五章：旧 Runner 连
// 接新 Server（心跳没有携带新探针字段）时，Server 把它的 AI 工具与模型能力
// 标记为 unknown，后台清晰提示升级 Runner，绝不伪造可用状态。
//
// 本测试通过真实本地网络 HTTP 驱动：把真实 Handler 挂到
// httptest.NewServer 上，代表旧协议形状的心跳请求体（不含
// capabilities 字段）经真实 HTTP client 打到真实
// /api/v1/exec/heartbeat 路由，旧 Runner 的 claim 门请求同样走真实网络。
// 之后经真实 /api/status 与解析后的逐字段视图验证三件事——Web 投影里该
// Runner 在线但能力块缺席（unknown，不是伪造的可用）、运行期能力事实判为
// blocked 且每个诊断都是 unknown 族原因、能力门拒绝把模型工作派给这台
// Runner（不假可用）；同一台 Runner 补交真实探针后恢复派发，证明拒绝只来
// 自 unknown 而非其他状态。
//
// 证据边界：本测试只回放旧协议形状的心跳请求，没有运行旧版 Runner 二进制。

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const compatOldRunnerID = "aaaaaaaaaaaa0001"

// compatOldHeartbeat posts one representative old-protocol heartbeat over
// the real local HTTP listener: the legacy RunnerSnapshot fields only, no
// capabilities block anywhere in the bytes on the wire.
func compatOldHeartbeat(t *testing.T, srv *httptest.Server, startedAt string) {
	t.Helper()
	body := `{"id":"` + compatOldRunnerID + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `"}`
	if strings.Contains(body, "capabilities") {
		t.Fatal("old heartbeat fixture must not carry capabilities")
	}
	compatPost(t, srv, execPath+"heartbeat", "Bearer exec-secret", "", body)
}

// compatPost sends one real HTTP request against the live test server and
// asserts a 2xx status.
func compatPost(t *testing.T, srv *httptest.Server, path, auth, claim, body string) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", auth)
	if claim != "" {
		req.Header.Set("X-ClickVibe-Claim", claim)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		t.Fatalf("POST %s: %d %s", path, res.StatusCode, got)
	}
	return got
}

func compatStatusCapability(t *testing.T, h http.Handler) *runtimeCapabilityStatusView {
	t.Helper()
	pvs := webStatusProjects(t, h)
	for _, pv := range pvs {
		if pv.Name == "demo" {
			return pv.RuntimeCapability
		}
	}
	t.Fatal("demo project not in /api/status")
	return nil
}

// TestCompat1090OldRunnerNewServerCapabilityUnknown: an old Runner's plain
// heartbeat leaves every AI capability unknown — never available — the Web
// projection says so with the upgrade hint, the runtime capability fact is
// blocked with unknown-family diagnostics, and the claim gate refuses the
// dispatch; a real probe report from the same Runner re-opens dispatch.
func TestCompat1090OldRunnerNewServerCapabilityUnknown(t *testing.T) {
	s, h, _, _, _ := modelEnv(t)
	// Real local network listener: every old-Runner request below travels
	// over HTTP, not an in-memory recorder.
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	_ = s
	startedAt := time.Now().UTC().Format(time.RFC3339)
	compatOldHeartbeat(t, srv, startedAt)

	// Web status, parsed per field for this Runner: online, and its
	// capability block stays absent — unknown, not fabricated. The other
	// Runner-shaped fields (capacity, version) carry the reported values.
	v, _ := capStatusJSON(t, h)
	var old *runnerView
	for i := range v.Runners {
		if v.Runners[i].ID == compatOldRunnerID {
			old = &v.Runners[i]
		}
	}
	if old == nil {
		t.Fatalf("old runner missing from /api/status: %+v", v.Runners)
	}
	if !old.Online || old.Capabilities != nil || old.Capacity != 1 || old.Version != "dev" {
		t.Fatalf("old runner projection must be online+unknown: %+v", old)
	}

	// A resolved model requirement makes the fact speak: blocked, and the
	// only Runner is unsatisfied with the unknown-CLI diagnostic that names
	// the upgrade path. The requirement is saved while a capable probe is
	// on record, then the Runner restarts as an old binary: its plain
	// heartbeat (a newer process, no capability block) is the only report.
	modelBeat(t, h, compatOldRunnerID, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	startedAt = time.Now().Add(time.Second).UTC().Format(time.RFC3339)
	compatOldHeartbeat(t, srv, startedAt)
	rc := compatStatusCapability(t, h)
	if rc == nil || !rc.Blocked || rc.Error != nil {
		t.Fatalf("runtime capability fact: %+v", rc)
	}
	if len(rc.Runners) != 1 || rc.Runners[0].ID != compatOldRunnerID || rc.Runners[0].Satisfied || !rc.Runners[0].Online {
		t.Fatalf("runner fact: %+v", rc.Runners)
	}
	if len(rc.Runners[0].Diagnostics) == 0 {
		t.Fatalf("unknown runner must carry diagnostics: %+v", rc.Runners[0])
	}
	sawUnknownWording := false
	for _, d := range rc.Runners[0].Diagnostics {
		if d.Reason != RuntimeCapabilityReasonCLIUnknown || d.State != "unknown" {
			t.Fatalf("old runner diagnostic must be unknown-family: %+v", d)
		}
		if strings.Contains(d.Message, "旧 Runner") {
			sawUnknownWording = true
		}
	}
	if !sawUnknownWording {
		t.Fatalf("diagnostics must hint the old Runner: %+v", rc.Runners[0].Diagnostics)
	}

	// The claim gate refuses the dispatch, over the same real HTTP
	// listener: unknown never satisfies, and the refusal is not an
	// execution failure (no lease, no wait, no lane move).
	got, code := compatGateClaim(t, srv, compatOldRunnerID)
	if got || code != http.StatusNoContent {
		t.Fatalf("old runner must not receive model work: got=%v code=%d", got, code)
	}

	// Discriminator: the same Runner reporting a real probe passes the same
	// gate, so the refusal above came from unknown, not from anything else.
	modelBeat(t, h, compatOldRunnerID, fullCLICaps(map[string][]string{"codex": {"gpt-x"}}))
	got, code = compatGateClaim(t, srv, compatOldRunnerID)
	if !got || code != http.StatusOK {
		t.Fatalf("probed runner must receive the dispatch: got=%v code=%d", got, code)
	}
	rc = compatStatusCapability(t, h)
	if rc == nil || rc.Blocked || len(rc.Runners) != 1 || !rc.Runners[0].Satisfied {
		t.Fatalf("probed runner fact must be satisfied: %+v", rc)
	}
}

// compatGateClaim drives the real authenticated exec claim route over the
// live listener with the Runner identification header and reports whether a
// job was handed out.
func compatGateClaim(t *testing.T, srv *httptest.Server, id string) (bool, int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+execPath+p.ClaimAny, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer exec-secret")
	req.Header.Set("X-ClickVibe-Runner-ID", id)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("claim route: %d %s", res.StatusCode, body)
	}
	return res.StatusCode == http.StatusOK, res.StatusCode
}
