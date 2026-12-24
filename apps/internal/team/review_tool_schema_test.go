package team

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// review872ToolList asks the real MCP handler which definitions the model sees
// for this reviewer, so the assertions cover the session-visible schema
// rather than an internal builder alone.
func review872ToolList(t *testing.T, m *member) map[string]modeltools.Definition {
	t.Helper()
	tm, _ := review872Team(m, map[string]string{"design.md": "digest-a"})
	sess := newSession(context.Background(), tm, m, false)
	r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	w := httptest.NewRecorder()
	sess.handler().ServeHTTP(w, r)
	if w.Code != 200 || !json.Valid(w.Body.Bytes()) {
		t.Fatal(w.Code, w.Body.String())
	}
	var out struct {
		Result struct {
			Tools []modeltools.Definition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	defs := make(map[string]modeltools.Definition, len(out.Result.Tools))
	for _, d := range out.Result.Tools {
		defs[d.Name] = d
	}
	return defs
}

func review872Team(m *member, archived map[string]string) (*team, *memSink) {
	sink := &memSink{}
	tm := &team{
		sink:    sink,
		members: map[string]*member{"qa": {id: "qa", role: "worker", archived: archived}},
		inbox:   map[string][]msg{},
		wake:    make(chan struct{}, 1),
	}
	if tm.members[m.id] == nil {
		tm.members[m.id] = m
	}
	return tm, sink
}

func review872CallTeam(t *testing.T, m *member, archived map[string]string) (*toolSession, *memSink) {
	t.Helper()
	tm, sink := review872Team(m, archived)
	return newSession(context.Background(), tm, m, false), sink
}

func TestReviewToolSchemasByInvitation(t *testing.T) {
	t.Parallel()
	tools := []string{"cv_approve", "cv_changes", "cv_wait"}
	for _, tc := range []struct {
		name       string
		mustObject string
	}{
		{"wholeIssue", ""},
		{"boundObject", "design.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &member{id: "rev", role: "reviewer", mustObject: tc.mustObject}
			defs := review872ToolList(t, m)
			for _, name := range tools {
				def, ok := defs[name]
				if !ok {
					t.Fatalf("%s is not offered to the reviewer", name)
				}
				var schema struct {
					Properties           map[string]json.RawMessage `json:"properties"`
					Required             []string                   `json:"required"`
					AdditionalProperties *bool                      `json:"additionalProperties"`
				}
				if err := json.Unmarshal(def.Schema, &schema); err != nil {
					t.Fatal(name, err)
				}
				if _, ok := schema.Properties["object_digest"]; ok {
					t.Fatalf("%s must not expose object_digest: %s", name, def.Schema)
				}
				if strings.Contains(string(def.Schema), "object_digest") {
					t.Fatalf("%s schema still names object_digest: %s", name, def.Schema)
				}
				if strings.Contains(def.Description, "object_digest") {
					t.Fatalf("%s description must not name the hidden digest argument: %s", name, def.Description)
				}
				if tc.mustObject == "" {
					raw, ok := schema.Properties["object"]
					if !ok {
						t.Fatalf("a whole-candidate invitation keeps explicit object for %s: %s", name, def.Schema)
					}
					var prop struct {
						Type        string `json:"type"`
						Description string `json:"description"`
					}
					if err := json.Unmarshal(raw, &prop); err != nil {
						t.Fatal(name, err)
					}
					if prop.Type != "string" {
						t.Fatalf("%s object must be a string: %s", name, raw)
					}
					for _, want := range []string{"shared archived report", "CV_ARTIFACT_DIR", "content digest", "never publishes the candidate"} {
						if !strings.Contains(prop.Description, want) {
							t.Fatalf("%s object description missing %q: %s", name, want, prop.Description)
						}
					}
					for _, want := range []string{
						"By default this conclusion judges the whole candidate",
						"Pass object only",
						"one shared archived report",
						"never publishes the candidate",
					} {
						if !strings.Contains(def.Description, want) {
							t.Fatalf("%s whole-candidate description missing %q: %s", name, want, def.Description)
						}
					}
				} else {
					if _, ok := schema.Properties["object"]; ok {
						t.Fatalf("a bound invitation hides object for %s: %s", name, def.Schema)
					}
					for _, want := range []string{
						"This invitation is bound to one shared archived object",
						"already binds its name and content digest",
						"without naming an object or digest",
					} {
						if !strings.Contains(def.Description, want) {
							t.Fatalf("%s bound description missing %q: %s", name, want, def.Description)
						}
					}
					if strings.Contains(def.Description, "Pass object only") {
						t.Fatalf("%s bound description invites the hidden object argument: %s", name, def.Description)
					}
				}
				for _, field := range []string{"summary", "scope", "acceptance", "evidence", "architecture", "findings"} {
					if _, ok := schema.Properties[field]; !ok {
						t.Fatalf("%s lost the %s field: %s", name, field, def.Schema)
					}
				}
				if !slices.Contains(schema.Required, "summary") {
					t.Fatalf("%s must keep summary required: %s", name, def.Schema)
				}
				if schema.AdditionalProperties == nil || *schema.AdditionalProperties {
					t.Fatalf("%s must keep additionalProperties=false: %s", name, def.Schema)
				}
			}
		})
	}
}

func TestReviewToolLegacyFieldsReachEveryFormalAction(t *testing.T) {
	t.Parallel()
	archived := map[string]string{"design.md": "digest-a", "other.md": "digest-a"}
	for _, tool := range []string{"cv_approve", "cv_changes", "cv_wait"} {
		t.Run(tool, func(t *testing.T) {
			m := &member{id: "rev", role: "reviewer", mustObject: "design.md", mustObjectDigest: "digest-a", invite: 1}
			sess, sink := review872CallTeam(t, m, archived)
			res := sess.call("1", tool, json.RawMessage(`{"summary":"ok","object":"other.md"}`))
			text := res.Content[0]["text"]
			if !res.IsError || !strings.Contains(text, "bound to object") || strings.Contains(text, "unexpected tool argument") {
				t.Fatalf("%s must still route a legacy conflicting object to validation: %q", tool, text)
			}
			if len(sink.reviewRounds) != 0 {
				t.Fatalf("%s recorded a conflicting object: %+v", tool, sink.reviewRounds)
			}
		})
	}
}

func TestReviewToolLegacyObjectArgumentsReachValidation(t *testing.T) {
	t.Parallel()
	archived := map[string]string{"design.md": "digest-a", "other.md": "digest-a"}
	approve := func(t *testing.T, m *member, args string) (string, bool, *memSink) {
		t.Helper()
		sess, sink := review872CallTeam(t, m, archived)
		res := sess.call("1", "cv_approve", json.RawMessage(args))
		if len(res.Content) == 0 {
			t.Fatal("empty tool result")
		}
		return res.Content[0]["text"], res.IsError, sink
	}
	whole := func() *member { return &member{id: "rev", role: "reviewer"} }
	bound := func() *member {
		return &member{id: "rev", role: "reviewer", mustObject: "design.md", mustObjectDigest: "digest-a", invite: 1}
	}

	t.Run("wholeExplicitObjectRecordsResolvedDigest", func(t *testing.T) {
		text, isErr, sink := approve(t, whole(), `{"summary":"the shared report holds","object":"design.md"}`)
		if isErr {
			t.Fatalf("explicit object must stay accepted: %s", text)
		}
		if len(sink.reviewRounds) != 1 || sink.reviewRounds[0].Object != "design.md" || sink.reviewRounds[0].ObjectDigest != "digest-a" {
			t.Fatalf("record must bind object name and program-resolved digest: %+v", sink.reviewRounds)
		}
	})

	t.Run("wholeExplicitMatchingDigestAccepted", func(t *testing.T) {
		text, isErr, sink := approve(t, whole(), `{"summary":"ok","object":"design.md","object_digest":"digest-a"}`)
		if isErr {
			t.Fatalf("legacy matching digest must stay accepted: %s", text)
		}
		if len(sink.reviewRounds) != 1 || sink.reviewRounds[0].ObjectDigest != "digest-a" {
			t.Fatalf("record must keep the resolved digest: %+v", sink.reviewRounds)
		}
	})

	t.Run("wholeExplicitWrongDigestRejected", func(t *testing.T) {
		text, isErr, sink := approve(t, whole(), `{"summary":"ok","object":"design.md","object_digest":"wrong"}`)
		if !isErr || !strings.Contains(text, "digest") || strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("legacy wrong digest must be checked, not ignored: %q", text)
		}
		if len(sink.reviewRounds) != 0 {
			t.Fatalf("a refused handoff records nothing: %+v", sink.reviewRounds)
		}
	})

	t.Run("wholeDigestWithoutObjectRejected", func(t *testing.T) {
		text, isErr, sink := approve(t, whole(), `{"summary":"ok","object_digest":"digest-a"}`)
		if !isErr || !strings.Contains(text, "digest") || strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("legacy digest without object must be checked: %q", text)
		}
		if len(sink.reviewRounds) != 0 {
			t.Fatalf("a refused handoff must not become a whole-candidate approval: %+v", sink.reviewRounds)
		}
	})

	t.Run("wholeEmptyLegacyValuesMeanOmitted", func(t *testing.T) {
		text, isErr, sink := approve(t, whole(), `{"summary":"ok","object":"","object_digest":""}`)
		if isErr {
			t.Fatalf("empty legacy values must not be refused as unknown: %s", text)
		}
		if len(sink.reviewRounds) != 1 || sink.reviewRounds[0].Object != "" || sink.reviewRounds[0].ObjectDigest != "" {
			t.Fatalf("empty values must stay omitted, not name an object: %+v", sink.reviewRounds)
		}
	})

	t.Run("boundExplicitMatchingValuesAccepted", func(t *testing.T) {
		text, isErr, sink := approve(t, bound(), `{"summary":"ok","object":"design.md","object_digest":"digest-a"}`)
		if isErr {
			t.Fatalf("matching legacy fields on a bound invitation stay accepted: %s", text)
		}
		if len(sink.reviewRounds) != 1 || sink.reviewRounds[0].Object != "design.md" || sink.reviewRounds[0].ObjectDigest != "digest-a" {
			t.Fatalf("bound record must keep the invited name and digest: %+v", sink.reviewRounds)
		}
	})

	t.Run("boundExplicitWrongObjectRejected", func(t *testing.T) {
		text, isErr, sink := approve(t, bound(), `{"summary":"ok","object":"other.md"}`)
		if !isErr || !strings.Contains(text, "bound to object") || strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("a conflicting legacy object must reach validation and fail: %q", text)
		}
		if len(sink.reviewRounds) != 0 {
			t.Fatalf("a conflicting object records nothing: %+v", sink.reviewRounds)
		}
	})

	t.Run("boundExplicitWrongDigestRejected", func(t *testing.T) {
		text, isErr, sink := approve(t, bound(), `{"summary":"ok","object":"design.md","object_digest":"wrong"}`)
		if !isErr || !strings.Contains(text, "digest") || strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("a conflicting legacy digest must reach validation and fail: %q", text)
		}
		if len(sink.reviewRounds) != 0 {
			t.Fatalf("a conflicting digest records nothing: %+v", sink.reviewRounds)
		}
	})

	t.Run("boundDigestOnlyRejected", func(t *testing.T) {
		text, isErr, sink := approve(t, bound(), `{"summary":"ok","object_digest":"wrong"}`)
		if !isErr || !strings.Contains(text, "digest") || strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("a legacy digest without object must not be dropped: %q", text)
		}
		if len(sink.reviewRounds) != 0 {
			t.Fatalf("a refused digest-only handoff records nothing: %+v", sink.reviewRounds)
		}
	})

	t.Run("boundEmptyLegacyValuesDoNotBreakInvocation", func(t *testing.T) {
		text, isErr, sink := approve(t, bound(), `{"summary":"ok","object":"","object_digest":""}`)
		if strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("empty legacy values are routed to validation: %q", text)
		}
		if !isErr && (len(sink.reviewRounds) != 1 || sink.reviewRounds[0].Object != "design.md" || sink.reviewRounds[0].ObjectDigest != "digest-a") {
			t.Fatalf("an accepted bound handoff still records the invited object: %+v", sink.reviewRounds)
		}
	})

	t.Run("unknownArgumentStillRejected", func(t *testing.T) {
		text, isErr, sink := approve(t, bound(), `{"summary":"ok","unexpected_field":"x"}`)
		if !isErr || !strings.Contains(text, "unexpected tool argument") {
			t.Fatalf("only historical object fields gain compatibility: %q", text)
		}
		if len(sink.reviewRounds) != 0 {
			t.Fatalf("refused argument records nothing: %+v", sink.reviewRounds)
		}
	})
}
