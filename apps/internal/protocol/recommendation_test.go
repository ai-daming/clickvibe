package protocol

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// NormalizeOptions matches the current cv_needs_input options trimming:
// surrounding whitespace removed, blank entries dropped, all-blank input
// collapses to a free-form nil.
func TestNormalizeOptions(t *testing.T) {
	cases := []struct {
		name string
		raw  []string
		want []string
	}{
		{"real choices", []string{" 允许自动切换 ", "", "   ", "暂不切换\n"}, []string{"允许自动切换", "暂不切换"}},
		{"plain question", nil, nil},
		{"blank only", []string{"", "  ", "\t"}, nil},
		{"empty slice", []string{}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeOptions(tc.raw); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("NormalizeOptions(%#v) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

// NormalizeRecommendedOption accepts the historical absent field, accepts an
// exact option member, and rejects a value outside the options — including a
// recommendation on a free-form question.
func TestNormalizeRecommendedOption(t *testing.T) {
	options := NormalizeOptions([]string{"方案 A", " 方案 B "})

	if got, err := NormalizeRecommendedOption(options, ""); err != nil || got != "" {
		t.Fatalf("empty recommendation = %q, %v; want \"\", nil", got, err)
	}
	if got, err := NormalizeRecommendedOption(nil, ""); err != nil || got != "" {
		t.Fatalf("empty recommendation without options = %q, %v; want \"\", nil", got, err)
	}
	// Whitespace around the recommendation is trimmed; the option itself was
	// already normalized.
	got, err := NormalizeRecommendedOption(options, " 方案 B ")
	if err != nil || got != "方案 B" {
		t.Fatalf("recommendation = %q, %v; want \"方案 B\", nil", got, err)
	}
	got, err = NormalizeRecommendedOption(options, "方案 C")
	if !errors.Is(err, ErrRecommendationInvalid) || got != "" {
		t.Fatalf("unknown recommendation = %q, %v; want ErrRecommendationInvalid", got, err)
	}
	got, err = NormalizeRecommendedOption(nil, "方案 A")
	if !errors.Is(err, ErrRecommendationInvalid) || got != "" {
		t.Fatalf("recommendation without options = %q, %v; want ErrRecommendationInvalid", got, err)
	}
}

// The recommended_option field round trips and stays absent for historical
// shapes; an old reader of the new JSON still sees only what it knows.
func TestCommentRecommendedOptionJSONCompatibility(t *testing.T) {
	const legacyJSON = `{"id":"c1","role":"lead","text":"?","options":["A","B"],"question_id":"q1"}`
	var c Comment
	if err := json.Unmarshal([]byte(legacyJSON), &c); err != nil {
		t.Fatal(err)
	}
	if c.RecommendedOption != "" {
		t.Fatalf("legacy comment decoded with recommendation: %+v", c)
	}

	full := Comment{
		ID: "c1", Role: "lead", Text: "?", RequestID: "q-live", NeedsInput: true,
		Options: []string{"方案 A", "方案 B"}, RecommendedOption: "方案 B", QuestionID: "q1",
	}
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

	// NeedsInput is a live Team signal (json:"-") and must never travel on
	// the wire, even when set in memory.
	if _, exists := fields["needs_input"]; exists {
		t.Fatalf("needs_input encoded despite json:-: %s", fields["needs_input"])
	}

	var decoded Comment
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	// Compare against the expected stored shape: NeedsInput stays false
	// because it is never encoded; every recommended-option question field
	// survives the round trip.
	stored := full
	stored.NeedsInput = false
	if !reflect.DeepEqual(decoded, stored) {
		t.Fatalf("stored comment changed after round trip: got %+v, want %+v", decoded, stored)
	}
	if decoded.RecommendedOption != "方案 B" || !reflect.DeepEqual(decoded.Options, full.Options) || decoded.QuestionID != full.QuestionID || decoded.RequestID != full.RequestID {
		t.Fatalf("recommended-question fields lost in round trip: %+v", decoded)
	}

	// A reader built for the old shape ignores the new field and keeps the
	// question text.
	var oldReader struct {
		Text    string   `json:"text"`
		Options []string `json:"options"`
	}
	if err := json.Unmarshal(data, &oldReader); err != nil {
		t.Fatal(err)
	}
	if oldReader.Text != "?" || !reflect.DeepEqual(oldReader.Options, []string{"方案 A", "方案 B"}) {
		t.Fatalf("old reader decoded %+v", oldReader)
	}

	// An unset recommendation is never encoded, matching the omitempty
	// contract of the sibling option fields.
	data, err = json.Marshal(Comment{ID: "c2", Role: "lead", Text: "自由说明即可？"})
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"options", "recommended_option", "question_id"} {
		if _, exists := fields[key]; exists {
			t.Fatalf("unset %s encoded as %s", key, fields[key])
		}
	}
}
