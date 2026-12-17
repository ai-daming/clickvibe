package intakeagent

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

func TestArtifactJSONTags(t *testing.T) {
	out, err := json.Marshal(Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "source_id") {
		t.Fatalf("empty source_id must be omitted: %s", out)
	}
	var back Artifact
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back.Name != "a.md" || back.ContentType != "text/markdown" || back.Content != "c" {
		t.Fatalf("round trip mismatch: %+v", back)
	}
	full, err := json.Marshal(Artifact{Name: "a", ContentType: "t", SourceID: "mat_1", Description: "d", Content: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(full), `"source_id":"mat_1"`) {
		t.Fatalf("source_id missing: %s", full)
	}
}

func TestArtifactPromptContract(t *testing.T) {
	prompt := ArtifactPrompt
	for _, want := range []string{"artifacts", "text/markdown", "text/html", "image/png", "base64", "artifacts 数组"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt misses %q", want)
		}
	}
	shapes := 0
	for _, line := range strings.Split(prompt, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `{"artifacts":`) {
			continue
		}
		shapes++
		var m struct {
			Artifacts []Artifact `json:"artifacts"`
		}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("artifact example %d does not parse: %v", shapes, err)
		}
		if len(m.Artifacts) == 0 {
			t.Fatalf("artifact example %d is empty", shapes)
		}
	}
	if shapes != 3 {
		t.Fatalf("want 3 runnable artifact examples, got %d", shapes)
	}
	// Existing spec shape examples must still be counted separately, and the
	// artifact examples must not collide with their line-start contract.
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `{"status":"`) {
			t.Fatalf("artifact prompt must not emit spec shape examples at line start: %s", line)
		}
	}
}

func TestArtifactOnlyDiscussionRoundIsAccepted(t *testing.T) {
	// Native tools only: the model attaches a deliverable and ends without
	// prose. No authorization, no scope change, nothing else may leak in.
	res, err := runNative(leadTestRequest(), "attach_artifact",
		`{"name":"标注.png","content_type":"image/png","source_id":"mat_1","description":"实测标注：登录入口红框为当前实际位置","content":"{\"boxes\":[{\"x\":1,\"y\":2,\"w\":3,\"h\":4}]}"}`, "")
	if err != nil || res.Intent != "" || res.Action != "" || res.Draft != nil || res.ScopeRestatement != "" || res.ScopeUnchanged || res.TargetBranch != nil {
		t.Fatalf("artifact-only round rejected or authorized: %+v err %v", res, err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].Name != "标注.png" || res.Artifacts[0].Display != "" {
		t.Fatalf("artifact not carried: %+v", res.Artifacts)
	}
}

func TestArtifactWithProseReplyStillValid(t *testing.T) {
	res, err := runNative(leadTestRequest(), "attach_artifact",
		`{"name":"路径.html","content_type":"text/html","display":"both","description":"交互说明","content":"<details><summary>第一步</summary></details>"}`,
		"登录入口的实测位置见标注。")
	if err != nil || res.Reply == "" || len(res.Artifacts) != 1 || res.Artifacts[0].Display != "both" {
		t.Fatalf("prose plus artifact round rejected: %+v err %v", res, err)
	}
}

func TestArtifactOnlyRoundCarriesNoScopeOrDecision(t *testing.T) {
	request := Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}
	base := Result{Artifacts: []Artifact{{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: "c"}}}
	for _, mutate := range []func(*Result){
		func(r *Result) { r.ScopeUnchanged = true },
		func(r *Result) { r.ScopeRestatement = "范围" },
		func(r *Result) { r.DecisionMessageID = "m9"; r.DecisionSenderOpenID = "ou" },
		func(r *Result) { r.DuplicateChoice = "reuse"; r.DuplicateIssue = 3 },
		func(r *Result) { r.PreflightEvidence = []PreflightEvidence{{Path: "a", Fact: "b"}} },
	} {
		res := base
		mutate(&res)
		if err := validatePhaseResult(res, request); err == nil {
			t.Fatalf("artifact-only round must stay a plain attachment: %+v", res)
		}
	}
	// A round with neither text nor artifacts is still an error.
	if err := validatePhaseResult(Result{}, request); err == nil {
		t.Fatal("truly empty round must keep failing")
	}
	// Invalid artifact shapes stay accepted here: downstream persistence and
	// error correction own the feedback.
	if err := validatePhaseResult(Result{Artifacts: []Artifact{{ContentType: "text/html"}}}, request); err != nil {
		t.Fatalf("invalid artifact must reach downstream for feedback: %v", err)
	}
}

func TestResultCarriesArtifacts(t *testing.T) {
	var res Result
	in := `{"intent":"supplement","reply":"r","artifacts":[{"name":"标注.png","content_type":"image/png","source_id":"mat_1","description":"示意","content":"{\"boxes\":[{\"x\":1,\"y\":2,\"w\":3,\"h\":4}]}"}]}`
	if err := json.Unmarshal([]byte(in), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].SourceID != "mat_1" {
		t.Fatalf("artifacts not parsed: %+v", res.Artifacts)
	}
	out, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"artifacts":[`) {
		t.Fatalf("artifacts not marshalled: %s", out)
	}
}

func TestSpecResultCarriesArtifacts(t *testing.T) {
	var m specModelResult
	in := `{"status":"ready","summary":"s","specification":"spec","evidence":[{"path":"a/b.go","fact":"f"}],"artifacts":[{"name":"规则.md","content_type":"text/markdown","description":"d","content":"# r"}]}`
	if err := parseBoundedJSON([]byte(in), &m); err != nil {
		t.Fatal(err)
	}
	res, err := m.specResult(SpecRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].ContentType != "text/markdown" {
		t.Fatalf("artifacts not carried into SpecResult: %+v", res)
	}
	empty := `{"status":"ready","summary":"s","specification":"spec","evidence":[{"path":"a/b.go","fact":"f"}]}`
	m = specModelResult{}
	if err := parseBoundedJSON([]byte(empty), &m); err != nil {
		t.Fatal(err)
	}
	res, err = m.specResult(SpecRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Artifacts != nil {
		t.Fatalf("empty artifacts must stay nil: %+v", res.Artifacts)
	}
	if s, err := json.Marshal(res); err != nil || strings.Contains(string(s), "artifacts") {
		t.Fatalf("omni artifacts must be omitted: %s %v", s, err)
	}
}

func TestSpecPromptMentionsArtifacts(t *testing.T) {
	prompt := buildSpecPrompt(SpecRequest{IssueNumber: 1}, strings.Repeat("a", 40), nil)
	if !strings.Contains(prompt, ArtifactPrompt) {
		t.Fatal("spec prompt must embed the shared artifact contract")
	}
	if !strings.Contains(prompt, "artifacts") {
		t.Fatal("spec prompt must allow the artifacts key next to the closed shapes")
	}
}

func TestDiscussionPromptCarriesArtifactContract(t *testing.T) {
	// The discussion-only tool contract must reach the real discussion
	// prompt; the spec prompt keeps the legacy JSON contract.
	prompt := buildIntakePrompt(Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}, nil, protocol.Intake{})
	if !strings.Contains(prompt, discussionArtifactPrompt) {
		t.Fatal("discussion prompt must embed the discussion artifact contract")
	}
	if !strings.Contains(prompt, "attach_artifact") {
		t.Fatal("discussion prompt must name the attach_artifact tool")
	}
}

// The discussion prompt speaks about the native attach_artifact tool in
// natural language: user-requested artifacts need no narrow trigger, HTML
// may carry inline styles and static layout, and "recorded" never means
// generated or delivered.
func TestDiscussionArtifactPromptContract(t *testing.T) {
	prompt := discussionArtifactPrompt
	for _, want := range []string{
		"attach_artifact", "text/markdown", "text/html", "image/png", "base64",
		"display", "file", "preview", "both", "source_id",
		"details/summary", "内联样式", "脚本", "已记录", "1..20",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("discussion artifact prompt misses %q", want)
		}
	}
	// The user may actively request any artifact or only the attachment; no
	// single narrow trigger gates that path.
	if strings.Contains(prompt, "只有当用户问具体位置") {
		t.Fatalf("user-requested artifacts must not be gated behind one trigger: %s", prompt)
	}
	if !strings.Contains(prompt, "主动索要") || !strings.Contains(prompt, "只要附件") {
		t.Fatalf("prompt must support requested and attachment-only rounds: %s", prompt)
	}
	// The native tools carry the shapes; the prompt must not demand
	// tool-format JSON output, nor collide with the spec shapes.
	for _, banned := range []string{"结果 JSON", `{"artifacts":`} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("prompt must not demand tool-format JSON %q", banned)
		}
	}
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `{"status":"`) {
			t.Fatalf("prompt must not emit spec shape examples at line start: %s", line)
		}
	}
}

func TestAttachArtifactToolSupportsDisplay(t *testing.T) {
	var schema map[string]any
	for _, def := range intakeTools(leadTestRequest()) {
		if def.Name == "attach_artifact" {
			schema = def.InputSchema
		}
	}
	if schema == nil {
		t.Fatal("attach_artifact is missing from discussion tools")
	}
	display, ok := schema["properties"].(map[string]any)["display"].(map[string]any)
	if !ok {
		t.Fatal("attach_artifact schema misses the display property")
	}
	enum, ok := display["enum"].([]string)
	if !ok || len(enum) != 3 {
		t.Fatalf("display enum = %v, want file/preview/both", display["enum"])
	}
	for _, want := range []string{"file", "preview", "both"} {
		if !slices.Contains(enum, want) {
			t.Fatalf("display enum misses %q: %v", want, enum)
		}
	}
	if _, required := schema["required"]; required {
		for _, name := range schema["required"].([]string) {
			if name == "display" {
				t.Fatal("display must stay optional: file is the default")
			}
		}
	}
}
