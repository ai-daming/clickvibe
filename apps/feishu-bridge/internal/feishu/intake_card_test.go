package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

type plainTextJSON struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardEnvelopeJSON struct {
	Schema string `json:"schema"`
	Config struct {
		UpdateMulti bool `json:"update_multi"`
	} `json:"config"`
	Header struct {
		Title    plainTextJSON `json:"title"`
		Template string        `json:"template"`
	} `json:"header"`
	Body struct {
		Elements []json.RawMessage `json:"elements"`
	} `json:"body"`
}

// decodeCard parses intakeCardJSON output, asserting envelope invariants.
func decodeCard(t *testing.T, card IntakeCardContent) cardEnvelopeJSON {
	t.Helper()
	var env cardEnvelopeJSON
	if err := json.Unmarshal([]byte(intakeCardJSON(card)), &env); err != nil {
		t.Fatalf("intakeCardJSON produced invalid JSON: %v", err)
	}
	if env.Schema != "2.0" {
		t.Errorf("schema = %q, want 2.0", env.Schema)
	}
	if !env.Config.UpdateMulti {
		t.Errorf("config.update_multi = false, want true")
	}
	if env.Header.Title.Tag != "plain_text" {
		t.Errorf("header title tag = %q, want plain_text", env.Header.Title.Tag)
	}
	return env
}

func joinedElements(env cardEnvelopeJSON) string {
	data, _ := json.Marshal(env.Body.Elements)
	return string(data)
}

func TestIntakeCardJSONPhaseHeaders(t *testing.T) {
	cases := []struct{ phase, title, template string }{
		{"intake", "点点正在分析需求", "blue"},
		{"running", "点点正在开发中", "blue"},
		{"reviewing", "点点正在审查代码", "indigo"},
		{"merging", "点点正在合并 PR", "wathet"},
		{"needs_input", "等待补充信息", "orange"},
		{"ready_to_merge", "等待合并审批", "orange"},
		{"reconcile", "需要人工核对", "red"},
		{"merged", "已完成并合并", "green"},
		{"cancelled", "本轮处理结束", "grey"},
	}
	for _, tc := range cases {
		env := decodeCard(t, IntakeCardContent{Phase: tc.phase, Timeline: []string{"步骤一"}})
		if env.Header.Title.Content != tc.title || env.Header.Template != tc.template {
			t.Errorf("phase %q header = (%q, %q), want (%q, %q)",
				tc.phase, env.Header.Title.Content, env.Header.Template, tc.title, tc.template)
		}
		if len(env.Body.Elements) != 1 {
			t.Errorf("phase %q body elements = %d, want only the progress panel", tc.phase, len(env.Body.Elements))
		}
	}
}

func TestIntakeCardJSONFallbackHeaders(t *testing.T) {
	// Empty and unknown phases share the legacy defaults in every state.
	states := []struct {
		name              string
		finished, waiting bool
		title, template   string
	}{
		{"active", false, false, "点点正在处理", "blue"},
		{"finished", true, false, "本轮处理结束", "grey"},
		{"finished waiting", true, true, "等待补充信息", "grey"},
	}
	for _, phase := range []string{"", "deploying", "MERGED", " needs_input ", "intake!"} {
		for _, st := range states {
			env := decodeCard(t, IntakeCardContent{Phase: phase, Finished: st.finished, WaitingForInput: st.waiting})
			if env.Header.Title.Content != st.title || env.Header.Template != st.template {
				t.Errorf("phase %q %s: header = (%q, %q), want (%q, %q)",
					phase, st.name, env.Header.Title.Content, env.Header.Template, st.title, st.template)
			}
		}
	}
}

func TestIntakeCardJSONResultDedupLegacyTitle(t *testing.T) {
	const issue = "https://github.com/acme/widget/issues/7"
	cases := []struct {
		name            string
		result          string
		waiting         bool
		wantElements    int
		wantResultBlock bool
	}{
		// A result equal to the new phase title must keep its block.
		{"result equals phase title", "已完成并合并 " + issue, false, 3, true},
		// A result equal to the legacy finished title must stay dropped.
		{"result equals legacy title", "等待补充信息", true, 2, false},
	}
	for _, tc := range cases {
		legacy := IntakeCardContent{Timeline: []string{"步骤一"}, Result: tc.result,
			IssueURL: issue, Finished: true, WaitingForInput: tc.waiting}
		phased := legacy
		phased.Phase = "merged"
		legacyEnv, phasedEnv := decodeCard(t, legacy), decodeCard(t, phased)
		if legacyBody, phasedBody := joinedElements(legacyEnv), joinedElements(phasedEnv); legacyBody != phasedBody {
			t.Errorf("%s: phased body differs from legacy:\nlegacy: %s\nphased: %s", tc.name, legacyBody, phasedBody)
		}
		if len(phasedEnv.Body.Elements) != tc.wantElements {
			t.Errorf("%s: body elements = %d, want %d", tc.name, len(phasedEnv.Body.Elements), tc.wantElements)
		}
		var link struct {
			Tag     string `json:"tag"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(phasedEnv.Body.Elements[0], &link); err != nil {
			t.Fatalf("%s: first block invalid: %v", tc.name, err)
		}
		if link.Tag != "markdown" || link.Content != "[查看 Issue]("+issue+")" {
			t.Errorf("%s: first block = (%q, %q), want issue link", tc.name, link.Tag, link.Content)
		}
		if !tc.wantResultBlock {
			continue
		}
		var result struct {
			Tag  string        `json:"tag"`
			Text plainTextJSON `json:"text"`
		}
		if err := json.Unmarshal(phasedEnv.Body.Elements[1], &result); err != nil {
			t.Fatalf("%s: result block invalid: %v", tc.name, err)
		}
		if result.Tag != "div" || result.Text.Content != "已完成并合并" {
			t.Errorf("%s: result block = (%q, %q), want div with issue URL stripped", tc.name, result.Tag, result.Text.Content)
		}
	}
}

func TestIntakeCardJSONFoldFollowsFinished(t *testing.T) {
	for _, tc := range []struct {
		finished bool
		expanded bool
	}{{false, true}, {true, false}} {
		env := decodeCard(t, IntakeCardContent{Phase: "running", Timeline: []string{"步骤一"}, Finished: tc.finished})
		var panel struct {
			Expanded bool `json:"expanded"`
		}
		if err := json.Unmarshal(env.Body.Elements[0], &panel); err != nil {
			t.Fatalf("progress panel invalid: %v", err)
		}
		if panel.Expanded != tc.expanded {
			t.Errorf("finished=%v expanded = %v, want %v", tc.finished, panel.Expanded, tc.expanded)
		}
	}
}

// --- Issue #237 F2: execution-progress card PATCH + read-only reconciliation
// GET over the strict single-request exchange machinery.

// okPatchAck is a Feishu message-PATCH success envelope.
const okPatchAck = `{"code":0,"msg":"success"}`

func executionSampleCard() IntakeCardContent {
	return IntakeCardContent{Phase: "running", Timeline: []string{"拉取 Issue", "编写补丁"}}
}

func cardReadOK(messageID, content string) string {
	return cardReadShape(map[string]any{
		"message_id": messageID, "msg_type": "interactive", "updated": true,
		"body": map[string]any{"content": content},
	})
}

func cardReadShape(item map[string]any) string {
	b, err := json.Marshal(map[string]any{
		"code": 0, "msg": "success", "data": map[string]any{"items": []any{item}},
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// indentedCard reformats the rendered card JSON with extra whitespace.
func indentedCard(t *testing.T, card IntakeCardContent) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(intakeCardJSON(card)), "", "\t"); err != nil {
		t.Fatalf("indent: %v", err)
	}
	return buf.String()
}

// newCardRoutes extends the shared mock with the message PATCH and GET
// routes; nil handlers get default success envelopes (GET echoes the sample
// card, whitespace-reformatted).
func newCardRoutes(t *testing.T, patch, get func(w http.ResponseWriter, r *http.Request)) (*mockFeishu, *reactionHits) {
	t.Helper()
	m := newMockFeishu(t)
	hits := &reactionHits{}
	if patch == nil {
		patch = func(w http.ResponseWriter, r *http.Request) { respondJSON(w, http.StatusOK, okPatchAck) }
	}
	if get == nil {
		get = func(w http.ResponseWriter, r *http.Request) {
			respondJSON(w, http.StatusOK, cardReadOK("om_1", indentedCard(t, executionSampleCard())))
		}
	}
	wrap := func(f func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits.add(r)
			f(w, r)
		}
	}
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", wrap(patch))
	mux.HandleFunc("GET /open-apis/im/v1/messages/om_1", wrap(get))
	return m, hits
}

// assertOneReadOnlyGet asserts the read back stayed exactly one GET and
// initiated no PATCH.
func assertOneReadOnlyGet(t *testing.T, hits *reactionHits, patches *atomic.Int64) {
	t.Helper()
	if got := hits.count(); got != 1 {
		t.Fatalf("expected exactly one GET, got %d", got)
	}
	if got := patches.Load(); got != 0 {
		t.Fatalf("read-only reconciliation must never PATCH, got %d patches", got)
	}
}

func TestPatchExecutionCardWire(t *testing.T) {
	card := executionSampleCard()
	m, hits := newCardRoutes(t, nil, nil)
	c := newTestClient(m.srv.URL, m.srv.Client())
	if err := c.PatchExecutionCard(context.Background(), "om_1", card); err != nil {
		t.Fatalf("patch: %v", err)
	}
	method, path, auth, body, hdr := hits.last()
	if method != http.MethodPatch || path != "/open-apis/im/v1/messages/om_1" || auth != "Bearer t-mock-token" {
		t.Fatalf("wire wrong: %s %s %s", method, path, auth)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type: %q", ct)
	}
	var sent struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if !executionCardContentEqual([]byte(intakeCardJSON(card)), []byte(sent.Content)) {
		t.Fatal("patched content must equal the rendered card JSON")
	}
	if got := hits.count(); got != 1 {
		t.Fatalf("expected one request, got %d", got)
	}
}

func TestPatchExecutionCardAcknowledgement(t *testing.T) {
	// Success is exactly HTTP 200 plus an explicitly parsed code=0. Definite
	// 400/403/404 refusals and known 200 semantic codes wrap
	// ErrIntakeCardRejected; 5xx stays ambiguous regardless of body code;
	// malformed/oversized acks are never confirmed. One request per call.
	cases := []struct {
		name     string
		status   int
		payload  string
		rejected bool
		want     []string
	}{
		{"success", 200, `{"code":0,"msg":"success"}`, false, nil},
		{"http-400", 400, `{"msg":"bad"}`, true, []string{"status=400", "code=unknown"}},
		{"http-403-html", 403, "<html>forbidden</html>", true, []string{"status=403"}},
		{"http-404-code", 404, `{"code":230002}`, true, []string{"status=404", "code=230002"}},
		{"code-230001", 200, `{"code":230001,"msg":"card rejected"}`, true, []string{"status=200", "code=230001"}},
		{"code-230099", 200, `{"code":230099}`, true, []string{"status=200", "code=230099"}},
		{"code-99991672", 200, `{"code":99991672}`, true, []string{"status=200", "code=99991672"}},
		{"http-500-rejected-code", 500, `{"code":99991672}`, false, []string{"not confirmed", "status=500", "code=99991672"}},
		{"http-502-html", 502, "<html>bad gateway</html>", false, []string{"not confirmed", "status=502", "code=unknown"}},
		{"http-200-html", 200, "<html>busy</html>", false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-truncated", 200, `{"code":0,"data":`, false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-missing-code", 200, `{"msg":"ok"}`, false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-wrong-code-type", 200, `{"code":"0"}`, false, []string{"not confirmed", "status=200", "code=unknown"}},
		{"http-200-other-code", 200, `{"code":99991668}`, false, []string{"not confirmed", "status=200", "code=99991668"}},
		{"http-200-oversized", 200, `{"code":0,"msg":"` + strings.Repeat("a", maxReactionAckBytes+16) + `"}`, false, []string{"not confirmed", "status=200", "code=unknown"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m, hits := newCardRoutes(t, func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			}, nil)
			c := newTestClient(m.srv.URL, m.srv.Client())
			err := c.PatchExecutionCard(context.Background(), "om_1", executionSampleCard())
			if tc.name == "success" {
				if err != nil {
					t.Fatalf("success ack failed: %v", err)
				}
			} else {
				assertSafeFailure(t, err)
				if got := errors.Is(err, ErrIntakeCardRejected); got != tc.rejected {
					t.Fatalf("ErrIntakeCardRejected=%v, want %v: %v", got, tc.rejected, err)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
			if got := hits.count(); got != 1 {
				t.Fatalf("expected exactly one request, got %d", got)
			}
		})
	}
}

func TestPatchExecutionCardSingleWrite(t *testing.T) {
	// One HTTP request per call: 307/308 redirects are never followed (the
	// success-answering target stays uncontacted), a torn connection
	// surfaces as a typed redacted EOF/closed cause, and invalid ids fail
	// closed before any request.
	const targetPath = "/open-apis/im/v1/redirected-patch-target"
	for _, status := range []int{307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var attempts, target atomic.Int64
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc(targetPath, func(w http.ResponseWriter, r *http.Request) { target.Add(1) })
			mux.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				respondRedirect(w, status, targetPath)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			err := c.PatchExecutionCard(context.Background(), "om_1", executionSampleCard())
			assertSafeFailure(t, err)
			if !strings.Contains(err.Error(), "status="+strconv.Itoa(status)) {
				t.Fatalf("redirect status lost: %v", err)
			}
			if attempts.Load() != 1 || target.Load() != 0 {
				t.Fatalf("attempts=%d target=%d, want one attempt, no follow", attempts.Load(), target.Load())
			}
		})
	}

	m2 := newMockFeishu(t)
	mux2 := m2.srv.Config.Handler.(*http.ServeMux)
	mux2.HandleFunc("PATCH /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("no hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // force RST where supported
		}
		_ = conn.Close()
	})
	c2 := newTestClient(m2.srv.URL, m2.srv.Client())
	err := c2.PatchExecutionCard(context.Background(), "om_1", executionSampleCard())
	assertSafeFailure(t, err)
	switch cause := strings.TrimPrefix(err.Error(), "feishu patch execution card: "); cause {
	case "connection closed", "connection reset":
	default:
		t.Fatalf("torn-connection cause: %q", cause)
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("cause not errors.Is-inspectable: %v", err)
	}

	m3, hits3 := newCardRoutes(t, nil, nil)
	c3 := newTestClient(m3.srv.URL, m3.srv.Client())
	for _, id := range []string{"", "bad/../id", "om_" + strings.Repeat("a", 65)} {
		if err := c3.PatchExecutionCard(context.Background(), id, executionSampleCard()); err == nil {
			t.Fatalf("PatchExecutionCard(%q) must fail", id)
		}
		if _, err := c3.ExecutionCardMatches(context.Background(), id, executionSampleCard()); err == nil {
			t.Fatalf("ExecutionCardMatches(%q) must fail", id)
		}
	}
	if got := hits3.count(); got != 0 {
		t.Fatalf("no requests may be issued for invalid ids, got %d", got)
	}
}

func TestExecutionCardMatchesReadback(t *testing.T) {
	card := executionSampleCard()

	// A whitespace-reformatted echo of the exact card matches, via one GET
	// carrying card_msg_content_type=user_card_content and no PATCH.
	var patches atomic.Int64
	m, hits := newCardRoutes(t, func(w http.ResponseWriter, r *http.Request) {
		patches.Add(1)
		respondJSON(w, http.StatusOK, okPatchAck)
	}, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("card_msg_content_type"); got != "user_card_content" {
			t.Errorf("card_msg_content_type = %q, want user_card_content", got)
		}
		respondJSON(w, http.StatusOK, cardReadOK("om_1", indentedCard(t, card)))
	})
	c := newTestClient(m.srv.URL, m.srv.Client())
	matches, err := c.ExecutionCardMatches(context.Background(), "om_1", card)
	if err != nil || !matches {
		t.Fatalf("matches=%v err=%v, want (true,nil)", matches, err)
	}
	method, path, _, _, _ := hits.last()
	if method != http.MethodGet || path != "/open-apis/im/v1/messages/om_1" {
		t.Fatalf("wire wrong: %s %s", method, path)
	}
	assertOneReadOnlyGet(t, hits, &patches)

	// Same header title (点点正在开发中), different body: a mismatch.
	other := IntakeCardContent{Phase: "running", Timeline: []string{"别的步骤"}}
	m2, hits2 := newCardRoutes(t, func(w http.ResponseWriter, r *http.Request) {
		patches.Add(1)
		respondJSON(w, http.StatusOK, okPatchAck)
	}, func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, cardReadOK("om_1", intakeCardJSON(other)))
	})
	c2 := newTestClient(m2.srv.URL, m2.srv.Client())
	if matches, err := c2.ExecutionCardMatches(context.Background(), "om_1", card); err != nil || matches {
		t.Fatalf("title-same body-different: matches=%v err=%v, want (false,nil)", matches, err)
	}
	assertOneReadOnlyGet(t, hits2, &patches)

	// A recalled message definitively no longer matches.
	m3, hits3 := newCardRoutes(t, nil, func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, cardReadShape(map[string]any{
			"message_id": "om_1", "msg_type": "interactive", "deleted": true,
			"body": map[string]any{"content": intakeCardJSON(card)},
		}))
	})
	c3 := newTestClient(m3.srv.URL, m3.srv.Client())
	if matches, err := c3.ExecutionCardMatches(context.Background(), "om_1", card); err != nil || matches {
		t.Fatalf("deleted: matches=%v err=%v, want (false,nil)", matches, err)
	}
	assertOneReadOnlyGet(t, hits3, &patches)
}

func TestExecutionCardMatchesInconclusive(t *testing.T) {
	// Malformed, unavailable, wrong-message, non-interactive, content-less
	// and transformed/lossy shapes are inconclusive — an error that must
	// never be read as a mismatch — with numeric status/code retained where
	// parseable. The read never initiates a PATCH.
	lossy := `{"type":"card","text":"点点正在开发中","elements":[]}`
	cases := []struct {
		name    string
		status  int
		payload string
		want    []string
	}{
		{"http-500-code", 500, `{"code":230002,"msg":"internal"}`, []string{"inconclusive card read", "status=500", "code=230002"}},
		{"http-404-html", 404, "<html>gone</html>", []string{"inconclusive card read", "status=404", "code=unknown"}},
		{"http-200-nonzero-code", 200, `{"code":230002}`, []string{"inconclusive card read", "status=200", "code=230002"}},
		{"http-200-html", 200, "<html>busy</html>", []string{"inconclusive card read", "status=200", "code=unknown"}},
		{"http-200-truncated", 200, `{"code":0,"data":{"items":[`, []string{"inconclusive card read", "status=200", "code=unknown"}},
		{"http-200-oversized", 200, `{"code":0,"msg":"` + strings.Repeat("a", maxReactionAckBytes+16) + `"}`, []string{"inconclusive card read", "status=200", "code=unknown"}},
		{"zero-items", 200, `{"code":0,"data":{"items":[]}}`, []string{"inconclusive card read", "0 items"}},
		{"wrong-typed-items", 200, `{"code":0,"data":{"items":"nope"}}`, []string{"inconclusive card read", "status=200", "code=0"}},
		{"wrong-message-id", 200, cardReadOK("om_other", intakeCardJSON(executionSampleCard())), []string{"inconclusive card read", "does not match requested message"}},
		{"text-message", 200, cardReadShape(map[string]any{"message_id": "om_1", "msg_type": "text", "body": map[string]any{"content": `{"schema":"2.0"}`}}), []string{"inconclusive card read", "not an interactive message"}},
		{"no-content", 200, cardReadShape(map[string]any{"message_id": "om_1", "msg_type": "interactive"}), []string{"inconclusive card read", "no card content"}},
		{"lossy-default-shape", 200, cardReadOK("om_1", lossy), []string{"inconclusive card read", "not the raw 2.0 card JSON"}},
		{"invalid-content-json", 200, cardReadOK("om_1", `{"schema":`), []string{"inconclusive card read", "not the raw 2.0 card JSON"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var patches atomic.Int64
			m, hits := newCardRoutes(t, func(w http.ResponseWriter, r *http.Request) {
				patches.Add(1)
				respondJSON(w, http.StatusOK, okPatchAck)
			}, func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			matches, err := c.ExecutionCardMatches(context.Background(), "om_1", executionSampleCard())
			if err == nil {
				t.Fatal("expected inconclusive error")
			}
			if matches {
				t.Fatal("inconclusive shape must never report a match")
			}
			assertSafeFailure(t, err)
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
			assertOneReadOnlyGet(t, hits, &patches)
		})
	}

	// Read transport failures keep the typed redacted cause and stay
	// inconclusive, never ErrIntakeCardRejected.
	m1, _ := newCardRoutes(t, nil, nil)
	c1 := newTestClient(m1.srv.URL, &http.Client{Transport: &http.Transport{DisableKeepAlives: true}})
	if _, err := c1.ExecutionCardMatches(context.Background(), "om_1", executionSampleCard()); err != nil {
		t.Fatalf("prime: %v", err)
	}
	m1.srv.Close()
	matches, err := c1.ExecutionCardMatches(context.Background(), "om_1", executionSampleCard())
	assertSafeFailure(t, err)
	if got := err.Error(); got != "feishu read execution card: connection refused" {
		t.Fatalf("refused cause: %q", got)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) || matches || errors.Is(err, ErrIntakeCardRejected) {
		t.Fatalf("inconclusive read: matches=%v err=%v", matches, err)
	}

	// A GET redirect is never followed: inconclusive, target uncontacted.
	const targetPath = "/open-apis/im/v1/redirected-read-target"
	var target atomic.Int64
	m2 := newMockFeishu(t)
	mux := m2.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc(targetPath, func(w http.ResponseWriter, r *http.Request) { target.Add(1) })
	mux.HandleFunc("GET /open-apis/im/v1/messages/om_1", func(w http.ResponseWriter, r *http.Request) {
		respondRedirect(w, 307, targetPath)
	})
	c2 := newTestClient(m2.srv.URL, m2.srv.Client())
	matches, err = c2.ExecutionCardMatches(context.Background(), "om_1", executionSampleCard())
	assertSafeFailure(t, err)
	if matches || !strings.Contains(err.Error(), "status=307") || target.Load() != 0 {
		t.Fatalf("redirected read must stay inconclusive: matches=%v err=%v target=%d", matches, err, target.Load())
	}
}

func TestExecutionCardContentEqualSemantic(t *testing.T) {
	// Key order and whitespace ignored; any nested difference, numeric
	// literal difference (UseNumber: no float rounding), trailing garbage,
	// truncation or invalid JSON is a mismatch.
	const sent = `{"a":1,"b":{"c":[1,2],"d":"x"},"t":"标题"}`
	cases := []struct {
		name string
		got  string
		want bool
	}{
		{"identical", sent, true},
		{"whitespace-and-key-order", `{ "t": "标题",
	"b": { "d": "x" , "c": [ 1 , 2 ] }, "a": 1 }`, true},
		{"same-title-different-body", `{"a":1,"b":{"c":[1,2],"d":"y"},"t":"标题"}`, false},
		{"same-title-missing-field", `{"a":1,"b":{"c":[1,2]},"t":"标题"}`, false},
		{"array-order-matters", `{"a":1,"b":{"c":[2,1],"d":"x"},"t":"标题"}`, false},
		{"big-int-literals-differ", `{"a":100000000000000001,"b":{"c":[1,2],"d":"x"},"t":"标题"}`, false},
		{"trailing-garbage", sent + ` garbage`, false},
		{"truncated", `{"a":1,`, false},
		{"title-only", `{"t":"标题"}`, false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := executionCardContentEqual([]byte(sent), []byte(tc.got)); got != tc.want {
				t.Fatalf("equal(%q, %q) = %v, want %v", sent, tc.got, got, tc.want)
			}
		})
	}
	card := executionSampleCard()
	if !executionCardContentEqual([]byte(intakeCardJSON(card)), []byte(indentedCard(t, card))) {
		t.Fatal("indented echo of rendered card must match")
	}
}
