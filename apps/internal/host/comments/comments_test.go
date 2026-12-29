package comments

import (
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Options and QuestionID survive the marker round trip verbatim, even when
// option text contains the marker terminator, newlines, unicode or spaces;
// the original body stays untouched. A reader that does not own the comment
// never decodes the metadata.
func TestCommentMarkerRoundTripsQuestionMetadata(t *testing.T) {
	cases := []struct {
		name string
		c    protocol.Comment
	}{
		{
			name: "options only",
			c: protocol.Comment{Role: "lead", RequestID: "req-q1", Text: "请选择图标颜色",
				Options: []string{"方案 A：保留现有接口", "方案 B：新增接口"}},
		},
		{
			name: "question reply",
			c: protocol.Comment{Role: "user", RequestID: "req-a1", Text: "方案 B：新增接口",
				QuestionID: "req-q1"},
		},
		{
			name: "both with marker-like option text and body",
			c: protocol.Comment{
				Role:       "lead",
				RequestID:  "req-q2",
				Text:       "请确认\n\n保留原话\n\n<!-- cv:fake-body:123 -->",
				QuestionID: "req-prev",
				Options: []string{
					"含 `-->` 结束符",
					"换行\n与\t制表",
					"中英文 mixed: 1/2",
					"  leading and trailing  ",
					"",
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := Encode(tc.c)
			prefix := "**" + roleNames[tc.c.Role] + "**\n\n" + tc.c.Text + "\n\n<!-- cv:" + tc.c.RequestID + ":"
			if !strings.HasPrefix(body, prefix) {
				t.Fatalf("original body or role header changed: %q", body)
			}
			if marker := strings.TrimPrefix(body, prefix); strings.Count(marker, "-->") != 1 || !strings.HasSuffix(marker, " -->") {
				t.Fatalf("option metadata leaked out of the trailing marker: %q", body)
			}
			got := Decode(protocol.Comment{ID: "c1", Author: "ghost", Text: body, At: time.Unix(0, 1)}, true)
			if got.ID != "c1" || got.Role != tc.c.Role || got.RequestID != tc.c.RequestID {
				t.Fatalf("identity lost: got %+v, want role %q request %q", got, tc.c.Role, tc.c.RequestID)
			}
			if got.Text != tc.c.Text {
				t.Fatalf("body changed: got %q, want %q", got.Text, tc.c.Text)
			}
			if !slices.Equal(got.Options, tc.c.Options) || got.QuestionID != tc.c.QuestionID {
				t.Fatalf("question metadata lost: got options %q question %q, want %q %q",
					got.Options, got.QuestionID, tc.c.Options, tc.c.QuestionID)
			}
			if got.Author != "" {
				t.Fatalf("own machine comment exposes author %q", got.Author)
			}
			if got.At.IsZero() || time.Since(got.At) > time.Minute {
				t.Fatalf("decoded time is not the write time: %v", got.At)
			}

			foreign := Decode(protocol.Comment{ID: "c2", Author: "alice", Text: body, At: time.Unix(0, 1)}, false)
			if foreign.Role != "user" || foreign.Author != "alice" || foreign.RequestID != "" ||
				foreign.Options != nil || foreign.QuestionID != "" || foreign.Text != body {
				t.Fatalf("foreign comment decoded machine metadata: %+v", foreign)
			}
		})
	}
}

// The recommended option (#1065) travels inside the same trailing marker and
// survives the round trip verbatim, including text with the marker terminator;
// a comment without one keeps the exact payload it had before the field existed.
func TestCommentMarkerRoundTripsRecommendedOption(t *testing.T) {
	c := protocol.Comment{
		Role: "lead", RequestID: "req-q1", Text: "请选择切换方式",
		Options:           []string{"允许自动切换", "先不切换"},
		RecommendedOption: "允许自动切换",
	}
	body := Encode(c)
	prefix := "**Lead**\n\n请选择切换方式\n\n<!-- cv:req-q1:"
	if !strings.HasPrefix(body, prefix) {
		t.Fatalf("original body or role header changed: %q", body)
	}
	got := Decode(protocol.Comment{ID: "c1", Author: "ghost", Text: body}, true)
	if !slices.Equal(got.Options, c.Options) || got.RecommendedOption != c.RecommendedOption || got.QuestionID != "" {
		t.Fatalf("recommendation lost: got options %q recommendation %q, want %q %q",
			got.Options, got.RecommendedOption, c.Options, c.RecommendedOption)
	}
	if got.Text != c.Text {
		t.Fatalf("body changed: got %q, want %q", got.Text, c.Text)
	}

	// A recommendation whose text carries the marker terminator still stays
	// inside the hidden marker.
	tricky := protocol.Comment{Role: "lead", RequestID: "req-q2", Text: "选一个",
		Options:           []string{"含 --> 结束符", "普通"},
		RecommendedOption: "含 --> 结束符"}
	trickyBody := Encode(tricky)
	if strings.Count(trickyBody, "<!-- cv:") != 1 || strings.Count(trickyBody[strings.Index(trickyBody, "<!-- cv:"):], "-->") != 1 {
		t.Fatalf("recommendation leaked out of the trailing marker: %q", trickyBody)
	}
	if got := Decode(protocol.Comment{ID: "c2", Text: trickyBody}, true); got.RecommendedOption != tricky.RecommendedOption {
		t.Fatalf("recommendation with marker text = %q, want %q", got.RecommendedOption, tricky.RecommendedOption)
	}

	// A reader that does not own the comment never decodes the recommendation.
	foreign := Decode(protocol.Comment{ID: "c3", Author: "alice", Text: body}, false)
	if foreign.RecommendedOption != "" || foreign.Options != nil {
		t.Fatalf("foreign comment decoded machine metadata: %+v", foreign)
	}
}

// A question written before recommended_option existed has no recommendation
// and keeps decoding as before; a comment with no recommendation emits the
// same marker bytes as before the field existed.
func TestCommentMarkerLegacyRecommendedOptionAbsent(t *testing.T) {
	legacy := protocol.Comment{Role: "lead", RequestID: "req-q1", Text: "选哪个？", Options: []string{"A", "B"}, QuestionID: "req-q1"}
	body := Encode(legacy)
	got := Decode(protocol.Comment{ID: "c1", Text: body}, true)
	if got.RecommendedOption != "" || !slices.Equal(got.Options, legacy.Options) || got.QuestionID != legacy.QuestionID {
		t.Fatalf("legacy comment gained a recommendation: %+v", got)
	}

	// The encoded marker for a question without a recommendation carries no
	// recommended_option key, so an older reader/older bytes stay identical.
	marker := body[strings.LastIndex(body, ":")+1 : len(body)-len(" -->")]
	payload, err := base64.RawURLEncoding.DecodeString(marker)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "recommended_option") {
		t.Fatalf("payload encoded an empty recommendation: %s", payload)
	}
}

// Records written before Options and QuestionID existed keep the legacy
// marker format and decode unchanged; comments without the new fields keep
// emitting that legacy marker so older readers still recognise them.
func TestLegacyCommentMarkerRemainsCompatible(t *testing.T) {
	const oldBody = "**Lead**\n\n旧问题原文\n\n<!-- cv:req-old:1700000000000000000 -->"
	got := Decode(protocol.Comment{ID: "c1", Author: "ghost", Text: oldBody}, true)
	if got.Role != "lead" || got.Text != "旧问题原文" || got.RequestID != "req-old" ||
		got.Options != nil || got.QuestionID != "" {
		t.Fatalf("legacy marker decoded wrong: %+v", got)
	}
	wantAt := time.Unix(0, 1700000000000000000)
	if !got.At.Equal(wantAt) {
		t.Fatalf("legacy marker time = %v, want %v", got.At, wantAt)
	}

	plain := Encode(protocol.Comment{Role: "lead", RequestID: "req-legacy", Text: "旧问题"})
	if !strings.HasPrefix(plain, "**Lead**\n\n旧问题\n\n<!-- cv:req-legacy:") ||
		!strings.HasSuffix(plain, " -->") || strings.Count(plain, "<!-- cv:") != 1 {
		t.Fatalf("legacy comment marker changed shape: %q", plain)
	}
	marker := strings.TrimSuffix(strings.TrimPrefix(plain, "**Lead**\n\n旧问题\n\n<!-- cv:req-legacy:"), " -->")
	if strings.Contains(marker, ":") || strings.Trim(marker, "0123456789") != "" {
		t.Fatalf("comment without question metadata emitted an extended marker: %q", plain)
	}
}

// A malformed extended marker is never trusted as question metadata: the
// comment degrades to the native user shape with its original body intact.
func TestMalformedQuestionMetadataIsNotTrusted(t *testing.T) {
	badPayloads := []string{
		"!!!",  // outside the marker charset, so the marker does not parse at all
		"e30=", // padded base64, not the emitted raw-url form
		base64.RawURLEncoding.EncodeToString([]byte("{not json")),
		base64.RawURLEncoding.EncodeToString([]byte(`{"options":"not a list"}`)),
	}
	for _, payload := range badPayloads {
		body := "**Lead**\n\n旧问题\n\n<!-- cv:req-1:1700000000000000000:" + payload + " -->"
		got := Decode(protocol.Comment{ID: "c1", Author: "ghost", Text: body, At: time.Unix(0, 2)}, true)
		if got.Role != "user" || got.RequestID != "" || got.Options != nil || got.QuestionID != "" {
			t.Fatalf("malformed payload %q decoded machine metadata: %+v", payload, got)
		}
		if got.Text != body || got.Author != "ghost" || !got.At.Equal(time.Unix(0, 2)) {
			t.Fatalf("malformed payload %q lost native comment fields: %+v", payload, got)
		}
	}
}

func TestWriteDeduplicatesQuestionMetadata(t *testing.T) {
	base := protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A"}
	cases := []struct {
		name     string
		existing protocol.Comment
		c        protocol.Comment
		wantErr  string
	}{
		{
			name:     "identical metadata is already applied",
			existing: protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}, QuestionID: "req-q1"},
			c:        protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}, QuestionID: "req-q1"},
		},
		{
			name:     "empty and nil options are the same content",
			existing: protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{}},
			c:        base,
		},
		{
			name:     "legacy record matches a legacy retry",
			existing: base,
			c:        base,
		},
		{
			name:     "different options conflict",
			existing: protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}, QuestionID: "req-q1"},
			c:        protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "C"}, QuestionID: "req-q1"},
			wantErr:  "different content",
		},
		{
			name:     "different question ID conflicts",
			existing: protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}, QuestionID: "req-q1"},
			c:        protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}, QuestionID: "req-q2"},
			wantErr:  "different content",
		},
		{
			name:     "optioned retry conflicts with legacy record",
			existing: base,
			c:        protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}},
			wantErr:  "different content",
		},
		{
			name:     "question ID retry conflicts with legacy record",
			existing: base,
			c:        protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", QuestionID: "req-q1"},
			wantErr:  "different content",
		},
		{
			name:     "identical recommendation is already applied",
			existing: protocol.Comment{Role: "lead", RequestID: "req-1", Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "A"},
			c:        protocol.Comment{Role: "lead", RequestID: "req-1", Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "A"},
		},
		{
			name:     "different recommendation conflicts",
			existing: protocol.Comment{Role: "lead", RequestID: "req-1", Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "A"},
			c:        protocol.Comment{Role: "lead", RequestID: "req-1", Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "B"},
			wantErr:  "different content",
		},
		{
			name:     "recommendation retry conflicts with legacy record",
			existing: protocol.Comment{Role: "lead", RequestID: "req-1", Text: "选哪个？", Options: []string{"A", "B"}},
			c:        protocol.Comment{Role: "lead", RequestID: "req-1", Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "A"},
			wantErr:  "different content",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			read := func() ([]protocol.Comment, error) {
				return []protocol.Comment{tc.existing}, nil
			}
			write := func(string) error {
				writes++
				return nil
			}
			err := Write(tc.c, read, write)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Write: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Write error = %v, want %q", err, tc.wantErr)
			}
			if writes != 0 {
				t.Fatalf("writes = %d, want none for an already-present or conflicting request", writes)
			}
		})
	}
}

type memoryComments struct {
	bodies []string
	reads  int
	fail   error
}

func (m *memoryComments) read() ([]protocol.Comment, error) {
	m.reads++
	if m.fail != nil {
		return nil, m.fail
	}
	out := make([]protocol.Comment, 0, len(m.bodies))
	for i, body := range m.bodies {
		out = append(out, Decode(protocol.Comment{ID: string(rune('a' + i)), Text: body, At: time.Unix(0, int64(i))}, true))
	}
	return out, nil
}

func (m *memoryComments) write(body string) error {
	m.bodies = append(m.bodies, body)
	return nil
}

// Through Write's real encode/decode cycle, an optioned question and a
// direct reply are each written once, an identical retry is accepted
// without another write, and later changes to either metadata field are
// refused against the stored record.
func TestWriteQuestionMetadataRoundTripAndReplay(t *testing.T) {
	m := &memoryComments{}
	question := protocol.Comment{
		Role: "lead", RequestID: "req-q1", Text: "请选择图标颜色",
		Options: []string{"方案 A：保留现有接口", "方案 B：新增接口"},
	}
	if err := Write(question, m.read, m.write); err != nil {
		t.Fatalf("Write question: %v", err)
	}
	reply := protocol.Comment{
		Role: "user", RequestID: "req-a1", Text: "方案 B：新增接口", QuestionID: "req-q1",
	}
	if err := Write(reply, m.read, m.write); err != nil {
		t.Fatalf("Write reply: %v", err)
	}
	if len(m.bodies) != 2 {
		t.Fatalf("stored comments = %d, want 2", len(m.bodies))
	}
	if err := Write(question, m.read, m.write); err != nil {
		t.Fatalf("replay question: %v", err)
	}
	if err := Write(reply, m.read, m.write); err != nil {
		t.Fatalf("replay reply: %v", err)
	}
	if len(m.bodies) != 2 {
		t.Fatalf("replay wrote again: stored comments = %d, want 2", len(m.bodies))
	}

	stored, err := m.read()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("stored comments = %d, want 2", len(stored))
	}
	if !reflect.DeepEqual(stored[0].Options, question.Options) || stored[0].QuestionID != "" || stored[0].Text != question.Text {
		t.Fatalf("stored question lost metadata or body: %+v", stored[0])
	}
	if stored[1].QuestionID != reply.QuestionID || stored[1].Text != reply.Text || stored[1].Options != nil {
		t.Fatalf("stored reply lost metadata or body: %+v", stored[1])
	}

	staleQuestion := question
	staleQuestion.Options = []string{"方案 A：保留现有接口", "方案 C：第三种"}
	if err := Write(staleQuestion, m.read, m.write); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("changed options error = %v, want conflict", err)
	}
	staleReply := reply
	staleReply.QuestionID = "req-q2"
	if err := Write(staleReply, m.read, m.write); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("changed question error = %v, want conflict", err)
	}
	if len(m.bodies) != 2 {
		t.Fatalf("conflicting writes changed stored comments = %d, want 2", len(m.bodies))
	}
}

// Failure paths around the one write attempt: metadata decides the read
// back too, and unknown outcomes are resolved by that read back.
func TestWriteQuestionMetadataFailurePaths(t *testing.T) {
	c := protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", QuestionID: "req-q1"}

	t.Run("read before write fails without asking for a write", func(t *testing.T) {
		writes := 0
		err := Write(c, func() ([]protocol.Comment, error) {
			return nil, errors.New("boom")
		}, func(string) error {
			writes++
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "read before write") || writes != 0 {
			t.Fatalf("err = %v, writes = %d", err, writes)
		}
	})

	t.Run("write reported failure but read back proves delivery", func(t *testing.T) {
		body := Encode(c)
		reads := 0
		err := Write(c, func() ([]protocol.Comment, error) {
			reads++
			if reads == 1 {
				return nil, nil
			}
			return []protocol.Comment{Decode(protocol.Comment{Text: body}, true)}, nil
		}, func(string) error {
			return errors.New("connection reset")
		})
		if err != nil {
			t.Fatalf("verified delivery must be accepted: %v", err)
		}
	})

	t.Run("write reported success but read back is missing", func(t *testing.T) {
		reads := 0
		err := Write(c, func() ([]protocol.Comment, error) {
			reads++
			return nil, nil
		}, func(string) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "missing after the write") {
			t.Fatalf("err = %v, want missing-after-write", err)
		}
	})

	t.Run("read back conflicts on question ID", func(t *testing.T) {
		wrong := c
		wrong.QuestionID = "req-q2"
		body := Encode(wrong)
		reads := 0
		err := Write(c, func() ([]protocol.Comment, error) {
			reads++
			if reads == 1 {
				return nil, nil
			}
			return []protocol.Comment{Decode(protocol.Comment{Text: body}, true)}, nil
		}, func(string) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "read back with different content") {
			t.Fatalf("err = %v, want read-back conflict", err)
		}
	})

	t.Run("read back fails after write", func(t *testing.T) {
		reads := 0
		writes := 0
		err := Write(c, func() ([]protocol.Comment, error) {
			reads++
			if reads == 1 {
				return nil, nil
			}
			return nil, errors.New("timeout")
		}, func(string) error {
			writes++
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "read back") || writes != 1 {
			t.Fatalf("err = %v, writes = %d", err, writes)
		}
	})

	t.Run("invalid metadata is rejected before any read or write", func(t *testing.T) {
		badQuestion := c
		badQuestion.QuestionID = string([]byte{0xff})
		badOption := c
		badOption.Options = []string{"ok", string([]byte{0xff})}
		badRecommendation := c
		badRecommendation.RecommendedOption = string([]byte{0xff})
		for _, bad := range []protocol.Comment{badQuestion, badOption, badRecommendation} {
			reads, writes := 0, 0
			err := Write(bad, func() ([]protocol.Comment, error) {
				reads++
				return nil, nil
			}, func(string) error {
				writes++
				return nil
			})
			if err == nil || reads != 0 || writes != 0 {
				t.Fatalf("invalid metadata: err = %v, reads = %d, writes = %d", err, reads, writes)
			}
		}
	})
}
