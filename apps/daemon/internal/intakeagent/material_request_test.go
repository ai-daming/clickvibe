package intakeagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

var materialDirectory = []string{
	"m-1",
	`m-2 "引用"`,
	"m-3\n换行",
	"m-4", "m-5", "m-6", "m-7", "m-8", "m-9",
}

var materialEight = []string{"m-1", "m-2", "m-4", "m-5", "m-6", "m-7", "m-8", "m-9"}

func discussionMaterialRequest() Request {
	return Request{phase: phaseDiscussion, RequesterOpenID: "u1", MaterialDirectory: materialDirectory}
}

func summaryMaterialRequest() Request {
	request := summaryTestRequest()
	request.MaterialDirectory = materialDirectory
	return request
}

func runMaterialJSON(req Request, out string) (Result, error) {
	return runNative(req, "read_materials", out, "")
}

func TestMaterialDirectoryPromptOnlyWhenPresent(t *testing.T) {
	empty := protocol.Intake{}
	with := buildIntakePrompt(discussionMaterialRequest(), nil, empty)
	without := buildIntakePrompt(Request{phase: phaseDiscussion, RequesterOpenID: "u1"}, nil, empty)
	encoded, err := json.Marshal(materialDirectory)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(with, string(encoded)) {
		t.Fatalf("prompt = %q, want the escaped material directory verbatim", with)
	}
	if !strings.Contains(with, "material_ids") {
		t.Fatal("prompt must explain the exclusive material_ids protocol")
	}
	if strings.Contains(without, "material_ids") || strings.Contains(without, "m-2") || strings.Contains(without, "换行") {
		t.Fatal("prompt without a directory must not mention material_ids or any directory line")
	}
	summary := buildIntakePrompt(summaryMaterialRequest(), nil, empty)
	if !strings.Contains(summary, string(encoded)) || !strings.Contains(summary, "material_ids") {
		t.Fatal("summary prompt must carry the same material protocol")
	}
}

func TestDiscussionMaterialRequestAccepted(t *testing.T) {
	res, err := runMaterialJSON(discussionMaterialRequest(), `{"material_ids":["m-1","m-2"]}`)
	if err != nil {
		t.Fatalf("runIntakeResult: %v", err)
	}
	if len(res.MaterialIDs) != 2 || res.MaterialIDs[0] != "m-1" || res.Intent != "" || res.Reply != "" {
		t.Fatalf("res = %+v, want an exclusive material request", res)
	}
	if res.Action != "" || res.Draft != nil {
		t.Fatal("material request had side effects")
	}
}

func TestMaterialRequestEightIdsAccepted(t *testing.T) {
	encoded, err := json.Marshal(materialEight)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := `{"material_ids":` + string(encoded) + `}`
	for name, request := range map[string]Request{
		"discussion": discussionMaterialRequest(),
		"summary":    summaryMaterialRequest(),
	} {
		res, err := runMaterialJSON(request, out)
		if err != nil {
			t.Fatalf("%s: eight ids rejected: %v", name, err)
		}
		if len(res.MaterialIDs) != 8 || res.MaterialIDs[1] != materialEight[1] || res.MaterialIDs[2] != materialEight[2] {
			t.Fatalf("%s: res = %+v", name, res)
		}
	}
}

func TestDiscussInspectThenMaterialsInSameTurn(t *testing.T) {
	req := summaryMaterialRequest()
	req.LoadMaterials = func(_ context.Context, ids []string) (string, error) {
		if len(ids) != 8 || ids[7] != materialEight[7] {
			t.Fatalf("material ids=%v", ids)
		}
		return "附件原件", nil
	}
	lead := &leadTurn{req: req, sha: "fixture", snap: t.TempDir()}
	ctx := context.WithValue(t.Context(), leadKey{}, lead)
	res, err := runIntakeResult(ctx, func(ctx context.Context) ([]byte, error) {
		if _, err := executeTool(ctx, "inspect_repo", []byte("{}")); err != nil {
			return nil, err
		}
		args, _ := json.Marshal(map[string]any{"material_ids": materialEight})
		text, err := executeTool(ctx, "read_materials", args)
		return []byte(text), err
	}, req)
	if err != nil || res.Reply != "附件原件" || res.Investigate || res.MaterialIDs != nil {
		t.Fatalf("same-round reads: %+v, err=%v", res, err)
	}
}

func TestSummaryMaterialRequestDirectWithoutRepair(t *testing.T) {
	calls := 0
	invoke := func(ctx context.Context) ([]byte, error) {
		calls++
		return nil, recordTool(ctx, "read_materials", []byte(`{"material_ids":["m-1"]}`))
	}
	res, err := runIntakeResult(context.Background(), invoke, summaryMaterialRequest())
	if err != nil {
		t.Fatalf("runSummaryResult: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want a direct return without repair", calls)
	}
	if len(res.MaterialIDs) != 1 || res.MaterialIDs[0] != "m-1" {
		t.Fatalf("res = %+v", res)
	}
}

func TestSummaryMaterialRequestFenceIsInert(t *testing.T) {
	body := "说明文字\n```clickvibe-result\n{\"material_ids\":[\"m-1\",\"m-2\"]}\n```\n结尾文字"
	res, err := runIntakeResult(t.Context(), func(context.Context) ([]byte, error) { return []byte(body), nil }, summaryMaterialRequest())
	if err != nil || res.MaterialIDs != nil || res.Reply != body || res.Draft != nil {
		t.Fatal(res, err)
	}
	res, err = runNative(summaryMaterialRequest(), "read_materials", `{"material_ids":["m-1","m-2"]}`, body)
	if err != nil || len(res.MaterialIDs) != 2 || res.Draft != nil || res.Intent != "" {
		t.Fatal(res, err)
	}
}

func TestMaterialRequestRejections(t *testing.T) {
	aliasedDraft := `{"MATERIAL_IDS":null,` + strings.TrimPrefix(sampleDraft, "{")
	outputs := map[string]string{
		"empty array":                     `{"material_ids":[]}`,
		"null ids":                        `{"material_ids":null}`,
		"nine ids":                        `{"material_ids":["1","2","3","4","5","6","7","8","9"]}`,
		"non-string id":                   `{"material_ids":[1]}`,
		"duplicate ids":                   `{"material_ids":["m-1","m-1"]}`,
		"blank id":                        `{"material_ids":[""]}`,
		"untrimmed id":                    `{"material_ids":[" m-1 "]}`,
		"control char id":                 `{"material_ids":["m-\u00071"]}`,
		"with intent":                     `{"intent":"supplement","material_ids":["m-1"]}`,
		"with unknown intent":             `{"intent":"fetch","material_ids":["m-1"]}`,
		"with empty intent":               `{"intent":"","material_ids":["m-1"]}`,
		"with reply":                      `{"material_ids":["m-1"],"reply":"请补充原件"}`,
		"with draft":                      `{"material_ids":["m-1"],"issue_draft":{"title":"t","goal":"g","acceptance_criteria":"a"}}`,
		"with decision":                   `{"material_ids":["m-1"],"decision_message_id":"m1","decision_sender_open_id":"u1"}`,
		"with duplicate":                  `{"material_ids":["m-1"],"duplicate_choice":"new"}`,
		"with investigate":                `{"material_ids":["m-1"],"investigate":true}`,
		"with preflight evidence":         `{"material_ids":["m-1"],"preflight_evidence":[{"path":"a.go","fact":"f"}]}`,
		"unknown field":                   `{"material_ids":["m-1"],"authorization":"granted"}`,
		"uppercase alias with reply":      `{"MATERIAL_IDS":[],"reply":"ok"}`,
		"uppercase alias null with draft": aliasedDraft,
		"repeated key":                    `{"material_ids":["m-1"],"material_ids":["m-2"]}`,
		"mixed case keys":                 `{"material_ids":["m-1"],"MATERIAL_IDS":["m-2"]}`,
	}
	requests := map[string]Request{
		"discussion": discussionMaterialRequest(),
		"summary":    summaryMaterialRequest(),
	}
	for name, out := range outputs {
		for phaseName, request := range requests {
			if _, err := runMaterialJSON(request, out); err == nil {
				t.Fatalf("%s (%s): expected rejection", name, phaseName)
			}
		}
	}
	for phaseName, request := range requests {
		noDir := request
		noDir.MaterialDirectory = nil
		if _, err := runMaterialJSON(noDir, `{"material_ids":["m-1"]}`); err == nil {
			t.Fatalf("without directory (%s): expected rejection", phaseName)
		}
	}
}

func TestSummaryCompleteDraftMustNotLeakMaterial(t *testing.T) {
	request := summaryMaterialRequest()
	request.Turns = []Turn{{MessageID: "m1", SenderOpenID: "u1", Role: RoleUser, Text: "请修复登录超时",
		Attachments: []AttachmentRef{{Path: "/private/att/screenshot.png", Name: "screenshot.png",
			Kind: AttachmentKindImage, Size: 10}}}}
	encoded, err := json.Marshal(materialDirectory)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	leaks := map[string]string{
		"attachment path":     summaryCompleteWith("修复登录超时", "用户能正常登录", "见 /private/att/screenshot.png"),
		"directory json":      summaryCompleteWith("修复登录超时", "用户能正常登录", "材料 "+string(encoded)),
		"attachment in goals": summaryCompleteWith("修复登录超时", "能打开 /private/att/screenshot.png", "登录后 30 秒掉线"),
	}
	for name, out := range leaks {
		if _, err := runDraftTool(request, out); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
	titleRequest := request
	titleRequest.MaterialDirectory = []string{"m-1", `m-2 "引"`}
	titleEncoded, err := json.Marshal(titleRequest.MaterialDirectory)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if utf8.RuneCountInString("修复 "+string(titleEncoded)) > 50 {
		t.Fatal("title leak case must stay within the title bound")
	}
	if _, err := runDraftTool(titleRequest, summaryCompleteWith("修复 "+string(titleEncoded), "用户能正常登录", "登录后 30 秒掉线")); err == nil {
		t.Fatal("directory in title: expected rejection")
	}
	kept := []string{
		sampleDraft,
		summaryCompleteWith("修复登录超时", "用户能正常登录", "材料编号 m-1 已读"),
	}
	for index, out := range kept {
		if !json.Valid([]byte(out)) {
			t.Fatalf("kept case %d is not valid JSON", index)
		}
		if _, err := runDraftTool(request, out); err != nil {
			t.Fatalf("kept case %d must stay accepted: %v", index, err)
		}
	}
	noDir := request
	noDir.MaterialDirectory = nil
	if _, err := runDraftTool(noDir, sampleDraft); err != nil {
		t.Fatalf("follow-up round without a directory must stay accepted: %v", err)
	}
	if _, err := runDraftTool(noDir, leaks["attachment path"]); err == nil {
		t.Fatal("follow-up round without a directory must still reject the private attachment path")
	}
	for _, empty := range [][]string{nil, {}} {
		plain := noDir
		plain.MaterialDirectory = empty
		plainOut := summaryCompleteWith("修复登录超时", "用户能正常登录", "空值 null 与空数组 []")
		if _, err := runDraftTool(plain, plainOut); err != nil {
			t.Fatalf("normal business text with an empty directory must stay accepted: %v", err)
		}
	}
}

func summaryCompleteWith(title, goal, problem string) string {
	payload := Result{
		Intent:               IntentComplete,
		Reply:                "好的",
		DecisionMessageID:    "m1",
		DecisionSenderOpenID: "u1",
		Draft: &Draft{
			Title: title, Goal: goal, ProblemEvidence: problem,
			NonGoals: "无", AcceptanceCriteria: "- 登录后保持会话超过 10 分钟",
		},
		DuplicateChoice: DupChoiceNew,
	}
	data, err := json.Marshal(payload.Draft)
	if err != nil {
		return ""
	}
	return string(data)
}
