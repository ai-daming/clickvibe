package intake

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// resErrText renders a tool error result's bounded message.
func resErrText(t *testing.T, res modeltools.Result) string {
	t.Helper()
	if len(res.Content) == 0 {
		return ""
	}
	return res.Content[0]["text"]
}

func relayDefinitions(h modeltools.Handler) []modeltools.Definition {
	return h.Definitions
}

// 只有带关联工单的轮次注入 cv_ticket_note；普通提问轮次没有该工具。
func TestRelayToolOnlyWithAssociations(t *testing.T) {
	withNote := &chatActions{note: newRelayAccess([]string{"1001"})}
	h := withNote.tools(modeltools.Handler{})
	found := false
	for _, d := range relayDefinitions(h) {
		if d.Name == "cv_ticket_note" {
			found = true
		}
	}
	if !found {
		t.Fatalf("associated round lacks cv_ticket_note tool")
	}
	plain := &chatActions{}
	h2 := plain.tools(modeltools.Handler{})
	for _, d := range relayDefinitions(h2) {
		if d.Name == "cv_ticket_note" {
			t.Fatalf("plain round must not carry cv_ticket_note")
		}
	}
}

func relayResult(t *testing.T, a *relayAccess, args string) modeltools.Result {
	t.Helper()
	h := (&chatActions{note: a}).tools(modeltools.Handler{})
	return h.Call("t1", "cv_ticket_note", json.RawMessage(args))
}

// 明确转交：目标在关联内且内容逐字明确时登记请求。
func TestRelayToolCapturesExplicitRequest(t *testing.T) {
	a := newRelayAccess([]string{"1001", "1002"})
	res := relayResult(t, a, `{"issue":"1001","text":"上传还需要支持 HEIC"}`)
	if res.IsError {
		t.Fatalf("unexpected tool error: %v", resErrText(t, res))
	}
	n := a.note()
	if n == nil || n.Issue != "1001" || n.Text != "上传还需要支持 HEIC" {
		t.Fatalf("captured note = %+v", n)
	}
}

// 目标不在关联内：拒绝（权限边界）。
func TestRelayToolRefusesOutsideAssociation(t *testing.T) {
	a := newRelayAccess([]string{"1001"})
	res := relayResult(t, a, `{"issue":"2002","text":"x"}`)
	if !res.IsError || !strings.Contains(resErrText(t, res), "关联") {
		t.Fatalf("expected association refusal, got %v", resErrText(t, res))
	}
	if a.note() != nil {
		t.Fatalf("refused call must not record a note")
	}
}

// 缺目标或缺内容：拒绝并要求澄清，不猜测发送。
func TestRelayToolRefusesAmbiguous(t *testing.T) {
	a := newRelayAccess([]string{"1001"})
	for _, args := range []string{`{"text":"x"}`, `{"issue":"1001"}`, `{"issue":"","text":"x"}`, `{"issue":"1001","text":"  "}`} {
		res := relayResult(t, a, args)
		if !res.IsError {
			t.Fatalf("args %q should be refused", args)
		}
	}
	if a.note() != nil {
		t.Fatalf("ambiguous calls must not record a note")
	}
}

// 超限内容：拒绝，不截断改写用户原话。
func TestRelayToolRefusesOversize(t *testing.T) {
	a := newRelayAccess([]string{"1001"})
	res := relayResult(t, a, `{"issue":"1001","text":"`+strings.Repeat("长", noteTextMaxRunes+1)+`"}`)
	if !res.IsError {
		t.Fatalf("oversize text should be refused")
	}
}

// 同轮第二次不同的转交请求：拒绝，不允许悄悄扩大范围。
func TestRelayToolRefusesSecondDifferentRequest(t *testing.T) {
	a := newRelayAccess([]string{"1001"})
	if res := relayResult(t, a, `{"issue":"1001","text":"a"}`); res.IsError {
		t.Fatalf("first call: %v", resErrText(t, res))
	}
	res := relayResult(t, a, `{"issue":"1001","text":"b"}`)
	if !res.IsError {
		t.Fatalf("second different request should be refused")
	}
	if n := a.note(); n == nil || n.Text != "a" {
		t.Fatalf("original note must stay: %+v", n)
	}
}

// 未知参数字段拒绝；Response.Note JSON 往返保持字段。
func TestRelayResponseRoundTrip(t *testing.T) {
	in := dialog.Response{Note: &dialog.RelayNote{Issue: "1001", Text: "hi"}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out dialog.Response
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Note == nil || out.Note.Issue != "1001" || out.Note.Text != "hi" {
		t.Fatalf("round trip lost note: %+v", out.Note)
	}
	empty, _ := json.Marshal(dialog.Response{})
	if strings.Contains(string(empty), "note") {
		t.Fatalf("empty response must omit note: %s", empty)
	}
}
