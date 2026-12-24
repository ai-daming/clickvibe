package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Legacy comment JSON without the option fields decodes as before, and an
// unset Options/QuestionID is never encoded.
func TestCommentOptionsJSONCompatibility(t *testing.T) {
	const legacyJSON = `{"id":"c1","role":"user","text":"你好"}`
	var c Comment
	if err := json.Unmarshal([]byte(legacyJSON), &c); err != nil {
		t.Fatal(err)
	}
	if c.Options != nil || c.QuestionID != "" {
		t.Fatalf("legacy comment decoded with options: %+v", c)
	}
	var fields map[string]json.RawMessage
	data, err := json.Marshal(Comment{ID: "c1", Role: "user", Text: "你好"})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"options", "question_id"} {
		if _, exists := fields[key]; exists {
			t.Fatalf("unset %s encoded as %s", key, fields[key])
		}
	}

	full := Comment{ID: "c1", Role: "user", Text: "A", Options: []string{"A", "B"}, QuestionID: "q1"}
	data, err = json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Comment
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, full) {
		t.Fatalf("comment changed after round trip: %+v", decoded)
	}

	// Readers with the old comment shape still see the text.
	var oldReader struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &oldReader); err != nil {
		t.Fatal(err)
	}
	if oldReader.Text != "A" {
		t.Fatalf("old reader decoded %+v", oldReader)
	}
}

// Legacy action JSON without question_id decodes as before, and a direct
// option answer round trips with the option text verbatim.
func TestActionQuestionIDJSONCompatibility(t *testing.T) {
	const legacyJSON = `{"project":"p","issue":"1","action":"reply","text":"好的"}`
	var a Action
	if err := json.Unmarshal([]byte(legacyJSON), &a); err != nil {
		t.Fatal(err)
	}
	if a.QuestionID != "" {
		t.Fatalf("legacy action decoded with question_id: %+v", a)
	}

	direct := Action{Project: "p", Issue: "1", Action: "reply", Text: "方案 B", QuestionID: "q1"}
	data, err := json.Marshal(direct)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if got := string(fields["question_id"]); got != `"q1"` {
		t.Fatalf("question_id JSON = %s, want \"q1\"", got)
	}
	var decoded Action
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, direct) {
		t.Fatalf("action changed after round trip: %+v", decoded)
	}
}
