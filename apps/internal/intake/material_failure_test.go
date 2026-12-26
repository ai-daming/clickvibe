package intake

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// One material failing must not take down the round: the read surfaces as
// a tool-level error the model can continue from, and the other materials
// stay readable.
func TestMaterialReadFailureKeepsRoundAlive(t *testing.T) {
	good := Attachment{ID: "m-good", Name: "ok.txt", ContentType: "text/plain"}
	bad := Attachment{ID: "m-bad", Name: "broken.png", ContentType: "image/png"}
	readFile := func(a Attachment) ([]byte, error) {
		if a.ID == bad.ID {
			return nil, &dialogFailure{msg: "material: upstream request failed"}
		}
		return []byte("可用文本"), nil
	}
	m := materialTurn{readFile: readFile, inputs: map[string]Attachment{good.ID: good, bad.ID: bad}, limit: 1024}
	if res := m.read(bad.ID); !res.IsError {
		t.Fatalf("failed material must be a tool error, got %+v", res)
	}
	res := m.read(good.ID)
	if res.IsError || !strings.Contains(resultText(res), "可用文本") {
		t.Fatalf("other material must stay readable, got %+v", res)
	}
	// A retransmitted read of the good material still works after the
	// failure; the failed one keeps failing without poisoning the turn.
	if res := m.read(good.ID); res.IsError {
		t.Fatalf("repeat read must stay readable, got %+v", res)
	}
	if res := m.read(bad.ID); !res.IsError {
		t.Fatalf("failed material must keep failing, got %+v", res)
	}
}

type dialogFailure struct{ msg string }

func (e *dialogFailure) Error() string { return e.msg }

// Retransmitted events reference the same attachment ID more than once;
// the turn's input set is keyed by ID, so the same material resolves to a
// single original no matter how many messages carry it or in which order
// they arrive.
func TestMaterialInputsCollapseRetransmittedEvents(t *testing.T) {
	a := Attachment{ID: "m1", Name: "voice.opus", ContentType: "audio/ogg"}
	readFile := func(Attachment) ([]byte, error) { return []byte("转写内容"), nil }
	m := materialTurn{readFile: readFile, inputs: map[string]Attachment{}, limit: 1024}
	// Same event retransmitted across two messages, out of order.
	for _, msg := range [][]Attachment{{{ID: "m2", Name: "shot.png", ContentType: "image/png"}, a}, {a}} {
		for _, att := range msg {
			if att.ID != "" {
				m.inputs[att.ID] = att
			}
		}
	}
	if len(m.inputs) != 2 {
		t.Fatalf("retransmitted events must collapse to one input per ID: %v", m.inputs)
	}
	if res := m.read("m1"); res.IsError || !strings.Contains(resultText(res), "转写内容") {
		t.Fatalf("retransmitted material must read once cleanly, got %+v", res)
	}
}

// Only one proposal is accepted per round. A retransmitted identical call
// is accepted; different content within the same round is refused, and the
// guard must hold under concurrent tool calls.
func TestProposalRetransmitConflictAndConcurrency(t *testing.T) {
	p := &proposal{}
	call := func(body string) modeltools.Result {
		return p.call("", "cv_draft", json.RawMessage(body))
	}
	first := call(testDraftJSON)
	if first.IsError {
		t.Fatalf("first draft must be accepted: %+v", first)
	}
	if again := call(testDraftJSON); again.IsError {
		t.Fatalf("retransmitted identical draft must be idempotent: %+v", again)
	}
	other := strings.Replace(testDraftJSON, "修复登录超时", "另一个标题", 1)
	if res := call(other); !res.IsError {
		t.Fatalf("a different draft in the same round must be refused: %+v", res)
	}
	if p.draft.Title != "修复登录超时" {
		t.Fatalf("refused draft must not overwrite: %+v", p.draft)
	}
	// Concurrent identical calls stay consistent.
	p2 := &proposal{}
	var wg sync.WaitGroup
	errs := make([]bool, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = p2.call("", "cv_draft", json.RawMessage(testDraftJSON)).IsError
		}(i)
	}
	wg.Wait()
	for i, isErr := range errs {
		if isErr {
			t.Fatalf("concurrent identical draft %d must be accepted", i)
		}
	}
	if p2.draft.Title != "修复登录超时" {
		t.Fatalf("unexpected draft after concurrent calls: %+v", p2.draft)
	}
}

// Malformed or out-of-order requests at the /v1/discuss boundary are
// rejected before any model or upstream call: a confirm without its
// pending candidate, a non-positive version, an empty discussion round,
// or missing scope/project.
func TestDiscussRejectsMalformedRetransmissions(t *testing.T) {
	const token = "private"
	cases := []struct{ name, body string }{
		{"confirm without pending", `{"scope":"s","project":"p","confirm":true,"messages":[{"role":"user","text":"ok"}]}`},
		{"non-positive version", `{"scope":"s","project":"p","nextVersion":0,"messages":[{"role":"user","text":"hi"}]}`},
		{"empty messages", `{"scope":"s","project":"p","nextVersion":1,"messages":[]}`},
		{"missing scope", `{"project":"p","nextVersion":1,"messages":[{"role":"user","text":"hi"}]}`},
		{"missing project", `{"scope":"s","nextVersion":1,"messages":[{"role":"user","text":"hi"}]}`},
		{"unknown field", `{"scope":"s","project":"p","nextVersion":1,"messages":[{"role":"user","text":"hi"}],"extra":1}`},
		{"trailing content", `{"scope":"s","project":"p","nextVersion":1,"messages":[{"role":"user","text":"hi"}]}{}`},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		Handler(Config{}, token).ServeHTTP(w, r)
		if w.Code != 400 || w.Body.Len() != 0 {
			t.Fatalf("%s: got %d %q", tc.name, w.Code, w.Body.String())
		}
	}
}

// resultText joins the text blocks of a tool result.
func resultText(r modeltools.Result) string {
	var b strings.Builder
	for _, c := range r.Content {
		if c["type"] == "text" {
			b.WriteString(c["text"])
		}
	}
	return b.String()
}

// A correction stated as the current message must reach the model verbatim
// in the current-message section, so the discussion, draft and applicable
// references adopt it over the earlier (contradicted) statement, which
// stays available in history only for checking against the original.
func TestPromptCarriesLatestCorrectionVerbatim(t *testing.T) {
	old := "我们要在超过 1000 个用户时自动扩容"
	hist := []message{
		{Role: "user", Text: old},
		{Role: "assistant", Text: "明白，自动扩容方案我记下了"},
	}
	correction := "更正：不要自动扩容，改为手动触发扩容，前面说的自动扩容作废"
	cur := message{Role: "user", Text: correction}
	raw := buildDiscussPrompt("demo", hist, &cur)
	if strings.Count(raw, correction) != 1 {
		t.Fatalf("correction must appear exactly once as the current message: %s", raw)
	}
	if !strings.Contains(raw, "Current Message") || strings.Contains(raw, old+"\n\n# ") {
		t.Fatalf("prompt must separate history from the current correction: %s", raw)
	}
	for _, want := range []string{"corrected", "old transcriptions", "unknown"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("standing instructions must demand correction priority (%s): %s", want, raw)
		}
	}
	if !strings.Contains(raw, old) {
		t.Fatalf("the superseded statement must stay in history for source checking: %s", raw)
	}
}
