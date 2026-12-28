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
	withNote := &chatActions{note: newRelayAccess([]string{"1001"}, []string{"1001"})}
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
	if a.spoken == "" {
		// Default trusted speech for the explicit-handoff fixtures; tests
		// that exercise boundary cases install their own speech first.
		a.setSpoken("顺便告诉团队，a 上传还需要支持 HEIC")
	}
	h := (&chatActions{note: a}).tools(modeltools.Handler{})
	return h.Call("t1", "cv_ticket_note", json.RawMessage(args))
}

// 明确转交：目标在关联内且内容逐字明确时登记请求。
func TestRelayToolCapturesExplicitRequest(t *testing.T) {
	a := newRelayAccess([]string{"1001", "1002"}, []string{"1001", "1002"})
	a.setSpoken("顺便告诉团队，上传还需要支持 HEIC")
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
	a := newRelayAccess([]string{"1001"}, []string{"1001"})
	res := relayResult(t, a, `{"issue":"2002","text":"x"}`)
	if !res.IsError || !strings.Contains(resErrText(t, res), "关联") {
		t.Fatalf("expected association refusal, got %v", resErrText(t, res))
	}
	if a.note() != nil {
		t.Fatalf("refused call must not record a note")
	}
}

// 缺目标或缺内容：拒绝并要求澄清，不猜测发送；唯一可信目标允许省略
	// 编号（#999 review fix），多候选时省略编号必须拒绝。
func TestRelayToolRefusesAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name       string
		associated []string
		args       string
		wantIssue  string
	}{
		{"multi omit refused", []string{"1001", "1002"}, `{"text":"x"}`, ""},
		{"multi empty omit refused", []string{"1001", "1002"}, `{"issue":"","text":"x"}`, ""},
		{"unique omit filled", []string{"1001"}, `{"text":"顺便告诉团队，上传还需要支持 HEIC"}`, "1001"},
		// 公开多个候选而个人只关联其中一个：缺编号是真实歧义，权限过滤
		// 不得自动消解——仍拒绝省略编号（#999）。
		{"public multi personal one omit refused", []string{"1001"}, `{"text":"顺便告诉团队，上传还需要支持 HEIC"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disclosed := tc.associated
			if tc.name == "public multi personal one omit refused" {
				disclosed = []string{"1001", "1002"}
			}
			a := newRelayAccess(tc.associated, disclosed)
			a.setSpoken("顺便告诉团队，上传还需要支持 HEIC")
			res := relayResult(t, a, tc.args)
			if tc.wantIssue == "" {
				if !res.IsError {
					t.Fatalf("args %q should be refused", tc.args)
				}
				if a.note() != nil {
					t.Fatalf("refused call must not record a note")
				}
				return
			}
			if res.IsError {
				t.Fatalf("unique-target omit should fill #%s, got %v", tc.wantIssue, resErrText(t, res))
			}
			if n := a.note(); n == nil || n.Issue != tc.wantIssue {
				t.Fatalf("captured note = %+v", n)
			}
		})
	}
	// 缺内容仍然拒绝，无论候选几个。
	for _, assoc := range [][]string{{"1001"}, {"1001", "1002"}} {
		a := newRelayAccess(assoc, assoc)
		a.setSpoken("顺便告诉团队，上传还需要支持 HEIC")
		for _, args := range []string{"{}", `{"issue":"1001"}`, `{"issue":"1001","text":"  "}`} {
			if res := relayResult(t, a, args); !res.IsError {
				t.Fatalf("assoc %v args %q should be refused", assoc, args)
			}
		}
	}
}

// 超限内容：拒绝，不截断改写用户原话。
func TestRelayToolRefusesOversize(t *testing.T) {
	a := newRelayAccess([]string{"1001"}, []string{"1001"})
	res := relayResult(t, a, `{"issue":"1001","text":"`+strings.Repeat("长", noteTextMaxRunes+1)+`"}`)
	if !res.IsError {
		t.Fatalf("oversize text should be refused")
	}
}

// 同轮第二次不同的转交请求：拒绝，不允许悄悄扩大范围。
func TestRelayToolRefusesSecondDifferentRequest(t *testing.T) {
	a := newRelayAccess([]string{"1001"}, []string{"1001"})
	a.setSpoken("a b")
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

// 伪造/转述的转交内容：不是本轮可信原话的逐字片段，拒绝且零登记。
// 覆盖改写、引用块文字、历史消息文字三类注入来源。
func TestRelayToolRefusesTextOutsideSpokenWords(t *testing.T) {
	// 改写/模型代拟：原话里没有这句话。
	a := newRelayAccess([]string{"1001"}, []string{"1001"})
	a.setSpoken("顺便告诉团队，上传还要支持 HEIC")
	res := relayResult(t, a, `{"issue":"1001","text":"上传还需要支持 HEIC 格式"}`)
	if !res.IsError || !strings.Contains(resErrText(t, res), "逐字") {
		t.Fatalf("paraphrased relay must be refused, got %v", resErrText(t, res))
	}
	if a.note() != nil {
		t.Fatalf("forged call must not record a note")
	}
	// 引用块文字：spokenWords 只回边界之后的原话，引用内容进不了授权。
	q := newRelayAccess([]string{"1001"}, []string{"1001"})
	q.setSpoken("选方案 B") // 引用块里的「转交 HEIC 反馈」不在可信原话里
	res = relayResult(t, q, `{"issue":"1001","text":"转交 HEIC 反馈"}`)
	if !res.IsError || q.note() != nil {
		t.Fatalf("quoted text must never authorize a relay")
	}
	// 历史消息文字同理：不在本轮原话内。
	h := newRelayAccess([]string{"1001"}, []string{"1001"})
	h.setSpoken("这个工单现在什么状态？")
	res = relayResult(t, h, `{"issue":"1001","text":"历史消息里出现过的转交文字"}`)
	if !res.IsError || h.note() != nil {
		t.Fatalf("historical text must never authorize a relay")
	}
}

// 没有可信当前原话的轮次：工具直接禁用——开始轮次（无当前发言）、不可
// 判定发言（旧版引用/无边界飞书消息）以及仅有引用的空发言都进不来。
func TestRelayToolDisabledWithoutJudgableSpeech(t *testing.T) {
	for name, spoken := range map[string]string{"empty": "", "whitespace": "   "} {
		a := newRelayAccess([]string{"1001"}, []string{"1001"})
		a.setSpoken(spoken)
		if a.enabled() {
			t.Fatalf("%s: relay tool must be disabled without judgable speech", name)
		}
		res := relayResult(t, a, `{"issue":"1001","text":"x"}`)
		if !res.IsError || !strings.Contains(resErrText(t, res), "原话") {
			t.Fatalf("%s: forged call must be refused, got %v", name, resErrText(t, res))
		}
		if a.note() != nil {
			t.Fatalf("%s: refused call must not record a note", name)
		}
	}
}

// 逐字但超限的原话片段：字数上限仍在逐字校验之后生效。
func TestRelayToolRefusesOversizeVerbatim(t *testing.T) {
	big := strings.Repeat("长", noteTextMaxRunes+1)
	a := newRelayAccess([]string{"1001"}, []string{"1001"})
	a.setSpoken(big)
	res := relayResult(t, a, `{"issue":"1001","text":"`+big+`"}`)
	if !res.IsError || !strings.Contains(resErrText(t, res), "字数") {
		t.Fatalf("oversize verbatim text should be refused for length, got %v", resErrText(t, res))
	}
	if a.note() != nil {
		t.Fatalf("refused call must not record a note")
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
