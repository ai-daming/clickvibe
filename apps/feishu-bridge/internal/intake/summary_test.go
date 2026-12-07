package intake

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type summaryFailureAgent struct {
	fakeAgent
	res Result
	err error
}

func (a *summaryFailureAgent) Intake(_ context.Context, req Request) (Result, error) {
	a.calls = append(a.calls, req)
	return a.res, a.err
}

func TestSummaryFailurePreservesCollectingHistoryAndFiles(t *testing.T) {
	complete := Result{Intent: IntentComplete, DecisionMessageID: "direct", DecisionSenderOpenID: "ou_req",
		Draft: &Draft{Title: "修复导出", Goal: "使按钮可用"}}
	_, malformed := parseIntakePhaseResult([]byte(`{"intent":"complete","api_key-fixture":}`), phaseSummary)
	for _, tc := range []struct {
		name, want string
		result     Result
		err        error
	}{
		{"timeout", "timeout after 3s", Result{}, errors.New("pi: timeout after 3s\nAuthorization: Bearer secret-fixture")},
		{"malformed", "valid JSON", Result{}, malformed},
		{"incomplete", "minimum business draft", complete, nil},
		{"follow-up", "哪种文件格式", Result{Intent: IntentUnclear, Reply: "哪种文件格式？\ntoken=secret-fixture"}, nil},
		{"already satisfied", "核对到的依据", pfHitResult(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, gh := newFakeStore(), &fakeGH{}
			ag := &summaryFailureAgent{res: tc.result, err: tc.err}
			s, _, _ := newTestService(t, fs, ag, gh)
			in := pfSeedIntake(t, fs, "summary-"+tc.name)
			pfAddUser(t, fs, in.ID, "direct", in.RequesterOpenID, "请新建 Issue：修复导出按钮坏了", false)
			if err := fs.AddAttachment(t.Context(), store.Attachment{
				IntakeID: in.ID, MessageID: "direct", FileName: "export.png", FileType: AttachmentKindImage,
			}); err != nil {
				t.Fatal(err)
			}
			s.processIntake(t.Context(), in)
			s.processIntake(t.Context(), in)
			got, err := fs.IntakeByID(t.Context(), in.ID)
			if err != nil || got.State != StateCollecting || len(gh.cfgDirs) != 0 || ag.callCount() != 1 ||
				ag.calls[0].phase != phaseSummary || len(ag.calls[0].Turns[0].Attachments) != 1 {
				t.Fatalf("summary failure state = %+v, err=%v, calls=%+v, GitHub=%+v", got, err, ag.calls, gh.cfgDirs)
			}
			rows, err := fs.Messages(t.Context(), in.ID)
			if err != nil || len(rows) == 0 || rows[0].MessageID != "direct" || len(fs.atts) != 1 {
				t.Fatalf("input lost: %+v, attachments=%+v, err=%v", rows, fs.atts, err)
			}
			lines := fs.noticeTexts()
			if len(lines) != 1 || !strings.Contains(lines[0], tc.want) ||
				strings.Contains(lines[0], "secret-fixture") || strings.Contains(lines[0], "api_key-fixture") {
				t.Fatalf("unsafe or absent phase response = %q", lines)
			}
			if tc.name != "already satisfied" && (!strings.Contains(lines[0], "建单摘要") || strings.ContainsAny(lines[0], "\r\n")) {
				t.Fatalf("summary failure must be a single-line phase notice: %q", lines[0])
			}
		})
	}
}

func TestDiscussionWireRejectsSummaryPayloadEvenWhenNull(t *testing.T) {
	for _, extra := range []string{`"issue_draft":null`, `"duplicate_choice":""`, `"preflight_difference":""`} {
		raw := []byte(`{"intent":"supplement","reply":"请确认",` + extra + `}`)
		if _, err := parseIntakePhaseResult(raw, phaseDiscussion); err == nil {
			t.Fatalf("discussion accepted summary field %s", extra)
		}
	}
}
