package intakeagent

import (
	"encoding/json"
	"strings"
	"testing"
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
