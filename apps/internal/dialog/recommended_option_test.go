package dialog

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The optional recommended_option field (#1065) survives a round trip and
// stays absent for legacy messages and pure free-form questions; an old
// reader of the new JSON still sees only what it knows.
func TestMessageRecommendedOptionJSONCompatibility(t *testing.T) {
	const legacyJSON = `{"at":"2026-01-01T00:00:00Z","role":"lead","text":"选哪个？","options":["A","B"],"question_id":"q1"}`
	var legacy Message
	if err := json.Unmarshal([]byte(legacyJSON), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.RecommendedOption != "" || !reflect.DeepEqual(legacy.Options, []string{"A", "B"}) || legacy.QuestionID != "q1" {
		t.Fatalf("legacy message decoded wrong: %+v", legacy)
	}

	full := Message{Role: "lead", Text: "选哪个？", Options: []string{"方案 A", "方案 B"},
		RecommendedOption: "方案 B", QuestionID: "q1"}
	data, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if got := string(fields["recommended_option"]); got != `"方案 B"` {
		t.Fatalf("recommended_option JSON = %s, want \"方案 B\"", got)
	}
	var decoded Message
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.RecommendedOption != full.RecommendedOption || !reflect.DeepEqual(decoded.Options, full.Options) || decoded.QuestionID != full.QuestionID {
		t.Fatalf("message changed after round trip: %+v", decoded)
	}

	// An old reader ignores the new field and keeps the question text.
	var oldReader struct {
		Text    string   `json:"text"`
		Options []string `json:"options"`
	}
	if err := json.Unmarshal(data, &oldReader); err != nil {
		t.Fatal(err)
	}
	if oldReader.Text != full.Text || !reflect.DeepEqual(oldReader.Options, full.Options) {
		t.Fatalf("old reader decoded %+v", oldReader)
	}

	// A message without a recommendation never encodes the field, matching
	// the omitempty contract of options and question_id.
	plain, err := json.Marshal(Message{Role: "user", Text: "自由说明"})
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := json.Unmarshal(plain, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["recommended_option"]; exists {
		t.Fatalf("unset recommended_option encoded as %s", fields["recommended_option"])
	}
}
