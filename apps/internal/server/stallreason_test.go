package server

// The list card's one-line stall reason: hold states recorded without an
// explicit detail derive a redacted, bounded reason from the authoritative
// admission and hold facts, while every recorded detail survives untouched
// and running/available/closed states never gain one.

import (
	"fmt"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestStallDetailCoversHoldStates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status string
		want   string
	}{
		{"approval", "等待批准合并 PR"},
		{"needs_input", "等待你答复，请打开工单处理"},
		{"paused", "已暂停，等待人工恢复"},
		{"running", ""},
		{"available", ""},
		{"closed", ""},
		{"starting", ""},
		{"queue", ""},
	}
	pr := p.Project{Name: "demo"}
	i := p.Issue{ID: "7", Title: "t"}
	for _, c := range cases {
		if got := stallDetail(pr, i, c.status); got != c.want {
			t.Fatalf("%s: got %q, want %q", c.status, got, c.want)
		}
	}
}

func TestStallDetailBlockedReasons(t *testing.T) {
	t.Parallel()
	pr := p.Project{Name: "demo"}
	if got := stallDetail(pr, p.Issue{Labels: []string{"draft"}}, "blocked"); got != "带排除标签 draft，暂不领取" {
		t.Fatalf("exclusion label: %q", got)
	}
	if got := stallDetail(pr, p.Issue{Labels: []string{"Clickvibe:Ignore"}}, "blocked"); got != "带排除标签 Clickvibe:Ignore，暂不领取" {
		t.Fatalf("exclusion label case: %q", got)
	}
	req := p.Project{Name: "demo", RequiredLabel: "clickvibe"}
	if got := stallDetail(req, p.Issue{}, "blocked"); got != "缺少所需标签 clickvibe，暂不领取" {
		t.Fatalf("required label: %q", got)
	}
	if got := stallDetail(req, p.Issue{Labels: []string{"clickvibe"}}, "blocked"); got != "等待依赖或项目条件满足，暂不领取" {
		t.Fatalf("admitted but blocked: %q", got)
	}
}

// A dynamic part — the configured required label text — passes
// Diagnostic's redaction and bound: hostile config text never smuggles
// raw secrets onto the card.
func TestStallDetailRedactsAndBounds(t *testing.T) {
	t.Parallel()
	label := "需要 password=secret " + strings.Repeat("长", 500)
	got := stallDetail(p.Project{Name: "demo", RequiredLabel: label}, p.Issue{}, "blocked")
	if strings.Contains(got, "secret") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("credential must be redacted: %q", got)
	}
	if len([]rune(got)) > 401 {
		t.Fatalf("reason must stay bounded: %d runes", len([]rune(got)))
	}
	if strings.ContainsAny(got, "\n\r") {
		t.Fatalf("reason must be single-line: %q", got)
	}
}

// A recorded detail is authoritative but still crosses the server's
// outbound boundary: a sensitive or multiline legacy hold detail is
// redacted, collapsed and bounded before it reaches the list card.
func TestDisplayItemSanitizesRecordedDetail(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	for _, c := range []struct{ hold, detail string }{
		{"approval", "等待评审，Bearer abc123 失败\n第二行堆栈\n第三行"},
		{"paused", "token=ghp_16C7e42F292c6912E7710c838347Ae178B4a 且\n需要人工恢复"},
		{"blocked", "password=hunter2 混在\r\n多行旧记录里"},
	} {
		i := p.Issue{ID: "sd-" + c.hold, Title: "held"}
		d := decision{Hold: c.hold, Detail: c.detail}
		if err := d.save(ctx, pr, i.ID); err != nil {
			t.Fatal(err)
		}
		it := s.item(pr.Name, i, d)
		if strings.ContainsAny(it.Detail, "\n\r") {
			t.Fatalf("%s: recorded detail must collapse to one line: %q", c.hold, it.Detail)
		}
		if strings.Contains(it.Detail, "abc123") || strings.Contains(it.Detail, "hunter2") || strings.Contains(it.Detail, "ghp_16") {
			t.Fatalf("%s: credential must be redacted: %q", c.hold, it.Detail)
		}
		if !strings.Contains(it.Detail, "[redacted]") {
			t.Fatalf("%s: credential must become [redacted]: %q", c.hold, it.Detail)
		}
		if len([]rune(it.Detail)) > 401 {
			t.Fatalf("%s: recorded detail must stay bounded: %d runes", c.hold, len([]rune(it.Detail)))
		}
	}
	// Benign recorded detail keeps its meaning through the boundary.
	i := p.Issue{ID: "sd-benign", Title: "held"}
	d := decision{Hold: "approval", Detail: "等待评审结论 #4"}
	if err := d.save(ctx, pr, i.ID); err != nil {
		t.Fatal(err)
	}
	if it := s.item(pr.Name, i, d); it.Detail != "等待评审结论 #4" {
		t.Fatalf("benign recorded detail must survive: %q", it.Detail)
	}
}

// The real dependency-blocked path: an eligibility refusal arms either a
// persisted automatic wait (waitLine) or the queryable wait map, and both
// details cross the same outbound boundary un-leaked.
func TestDisplayItemDependencyBlockedPaths(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	// Path 1: transient dependency failure — armWait persists waitLine as
	// the detail, exactly as claim does (delivery/server drive).
	i := p.Issue{ID: "dep-wait", Title: "dep"}
	d := decision{}
	if err := s.armWait(ctx, pr, i, &d, "claim", Safe(errMultilineSecret()), proofUnknown); err != nil {
		t.Fatal(err)
	}
	it := s.item(pr.Name, i, d)
	if it.Status != "blocked" {
		t.Fatalf("auto wait must read blocked, got %q", it.Status)
	}
	if strings.ContainsAny(it.Detail, "\n\r") || strings.Contains(it.Detail, "hunter2") {
		t.Fatalf("wait line must be one sanitized line: %q", it.Detail)
	}
	if !strings.Contains(it.Detail, "自动退避重试") {
		t.Fatalf("wait line keeps its retry explanation: %q", it.Detail)
	}
	// Path 2: permanent refusal — Safe(err) lands in the wait map and the
	// item renders it as the blocked reason.
	j := p.Issue{ID: "dep-set", Title: "dep2"}
	dj := decision{}
	if err := dj.save(ctx, pr, j.ID); err != nil {
		t.Fatal(err)
	}
	s.setWait(pr.Name, j.ID, Safe(errMultilineSecret()))
	it2 := s.item(pr.Name, j, dj)
	if it2.Status != "blocked" {
		t.Fatalf("wait map must read blocked, got %q", it2.Status)
	}
	if strings.ContainsAny(it2.Detail, "\n\r") || strings.Contains(it2.Detail, "hunter2") || !strings.Contains(it2.Detail, "[redacted]") {
		t.Fatalf("wait map detail must be one redacted line: %q", it2.Detail)
	}
}

func errMultilineSecret() error {
	return fmt.Errorf("依赖 #602 未完成：password=hunter2\nstack line 1\nstack line 2")
}

// A recorded detail is authoritative and survives untouched; the
// derivation only fills the gap.
func TestDisplayItemKeepsRecordedDetail(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	i := p.Issue{ID: "9", Title: "held"}
	d := decision{Hold: "approval", Detail: "等待评审结论 #4"}
	if err := d.save(ctx, pr, i.ID); err != nil {
		t.Fatal(err)
	}
	it := s.item(pr.Name, i, d)
	if it.Detail != "等待评审结论 #4" {
		t.Fatalf("recorded detail must survive: %q", it.Detail)
	}
}

// The derivation fills empty holds through the real list path.
func TestDisplayItemDerivesEmptyHoldDetail(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	for _, c := range []struct{ hold, want string }{
		{"approval", "等待批准合并 PR"},
		{"needs_input", "等待你答复，请打开工单处理"},
		{"paused", "已暂停，等待人工恢复"},
	} {
		i := p.Issue{ID: "d-" + c.hold, Title: "held"}
		d := decision{Hold: c.hold}
		if err := d.save(ctx, pr, i.ID); err != nil {
			t.Fatal(err)
		}
		it := s.item(pr.Name, i, d)
		if it.Detail != c.want {
			t.Fatalf("%s: got %q, want %q", c.hold, it.Detail, c.want)
		}
	}
	// An excluded issue blocked without a recorded wait also names its cause.
	i := p.Issue{ID: "d-excluded", Title: "excluded", Labels: []string{"wontfix"}}
	d := decision{}
	if err := d.save(ctx, pr, i.ID); err != nil {
		t.Fatal(err)
	}
	it := s.item(pr.Name, i, d)
	if it.Status != "blocked" || it.Detail != "带排除标签 wontfix，暂不领取" {
		t.Fatalf("excluded issue: status %q detail %q", it.Status, it.Detail)
	}
}
