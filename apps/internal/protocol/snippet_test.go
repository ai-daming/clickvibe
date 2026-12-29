package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestSnippetVersionHashesExactBody pins the version contract: the stable
// lowercase hex SHA-256 of the exact Markdown body bytes, so any byte
// change yields a new version and an identical body keeps the same one.
func TestSnippetVersionHashesExactBody(t *testing.T) {
	body := "# Go 测试纪律\n\n- 运行定向测试\n"
	sum := sha256.Sum256([]byte(body))
	want := hex.EncodeToString(sum[:])
	if got := SnippetVersion(body); got != want {
		t.Fatalf("SnippetVersion = %q, want %q", got, want)
	}
	if len(want) != 64 {
		t.Fatalf("version must be a 64-char hex digest: %q", want)
	}
	// Whitespace is part of the exact body: a trailing newline changes it.
	if SnippetVersion(body) == SnippetVersion(body+"\n") {
		t.Fatal("a trailing newline must change the body version")
	}
	if SnippetVersion(body) != SnippetVersion(strings.Clone(body)) {
		t.Fatal("identical bodies must share a version")
	}
}

// TestSnippetVersionContentAddressed pins determinism independent of display
// metadata: only the body feeds the hash.
func TestSnippetVersionContentAddressed(t *testing.T) {
	a := PromptSnippet{ID: "a", Name: "A", Body: "body", Version: SnippetVersion("body")}
	b := PromptSnippet{ID: "b", Name: "B", Description: "different", Tags: []string{"x"}, Body: "body", Version: SnippetVersion("body")}
	if a.Version != b.Version {
		t.Fatalf("same body must hash the same regardless of metadata: %q vs %q", a.Version, b.Version)
	}
	if a.Version == SnippetVersion("body ") {
		t.Fatal("a changed body must change the version")
	}
}

func manyTags(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "t" + strconv.Itoa(i)
	}
	return out
}

// TestNormalizeSnippetInputValidatesWrite checks every refusal and the
// normalization rules: the exact body is preserved, display fields are
// trimmed, tags de-duplicated in first-seen order and bounds enforced.
func TestNormalizeSnippetInputValidatesWrite(t *testing.T) {
	ok, err := NormalizeSnippetInput(SnippetInput{
		Name:        "  Go 测试  ",
		Description: "  描述  ",
		Tags:        []string{" Go ", "", "Go", "通用"},
		Body:        "\n  # 标题\n\n正文  \n",
	})
	if err != nil {
		t.Fatalf("valid input refused: %v", err)
	}
	if ok.Name != "Go 测试" || ok.Description != "描述" {
		t.Fatalf("display fields must be trimmed: %+v", ok)
	}
	if !slices.Equal(ok.Tags, []string{"Go", "通用"}) {
		t.Fatalf("tags must be trimmed and de-duplicated in order: %v", ok.Tags)
	}
	if ok.Body != "\n  # 标题\n\n正文  \n" {
		t.Fatalf("the exact Markdown body must be preserved verbatim, got %q", ok.Body)
	}

	for name, in := range map[string]SnippetInput{
		"blank body":     {Name: "x", Body: " \n\t "},
		"empty body":     {Name: "x", Body: ""},
		"empty name":     {Name: "  ", Body: "body"},
		"name too long":  {Name: strings.Repeat("字", MaxSnippetNameRunes+1), Body: "body"},
		"desc too long":  {Name: "x", Body: "body", Description: strings.Repeat("字", MaxSnippetDescriptionRunes+1)},
		"tag too long":   {Name: "x", Body: "body", Tags: []string{strings.Repeat("字", MaxSnippetTagRunes+1)}},
		"too many tags":  {Name: "x", Body: "body", Tags: manyTags(MaxSnippetTags + 1)},
		"body too large": {Name: "x", Body: strings.Repeat("a", MaxSnippetBodyBytes+1)},
	} {
		if _, err := NormalizeSnippetInput(in); !errors.Is(err, ErrSnippetInvalid) {
			t.Fatalf("%s: err = %v, want ErrSnippetInvalid", name, err)
		}
	}
	// The exact byte cap is accepted.
	if _, err := NormalizeSnippetInput(SnippetInput{Name: "x", Body: strings.Repeat("a", MaxSnippetBodyBytes)}); err != nil {
		t.Fatalf("body at the exact cap must be accepted: %v", err)
	}
	// The exact tag count cap is accepted.
	if _, err := NormalizeSnippetInput(SnippetInput{Name: "x", Body: "body", Tags: manyTags(MaxSnippetTags)}); err != nil {
		t.Fatalf("tags at the exact cap must be accepted: %v", err)
	}
}

// TestSnippetWireShape pins the JSON contract consumers rely on: wire
// names, optional fields omitted, and an empty reference list encoded as a
// JSON array (never null).
func TestSnippetWireShape(t *testing.T) {
	b, err := json.Marshal(PromptSnippet{ID: "go-test-discipline", Name: "Go", Body: "body", Version: "v", UpdatedAt: "2026-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"id":"go-test-discipline"`, `"name":"Go"`, `"body":"body"`, `"version":"v"`, `"updated_at":"2026-01-01T00:00:00Z"`} {
		if !strings.Contains(string(b), field) {
			t.Fatalf("snippet JSON missing %s: %s", field, b)
		}
	}
	for _, omitted := range []string{`"description"`, `"tags"`, `"builtin"`} {
		if strings.Contains(string(b), omitted) {
			t.Fatalf("optional field %s must be omitted when empty: %s", omitted, b)
		}
	}

	refs := SnippetReferences{SnippetID: "go-test-discipline", Version: "v", Refs: []string{}}
	rb, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rb), `"refs":[]`) || !strings.Contains(string(rb), `"snippet_id":"go-test-discipline"`) {
		t.Fatalf("empty references must stay an array with wire names: %s", rb)
	}

	// A view round-trips as a plain PromptSnippet: no builtin marker or
	// other derived field reaches the wire.
	v, err := json.Marshal(PromptSnippet{ID: "a", Name: "A", Body: "b", Version: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(v), "builtin") || !strings.Contains(string(v), `"id":"a"`) {
		t.Fatalf("snippet wire shape must be the plain record without builtin: %s", v)
	}
	var round PromptSnippet
	if err := json.Unmarshal(v, &round); err != nil {
		t.Fatalf("snippet round trip: %v", err)
	}
	if round.ID != "a" || round.Name != "A" {
		t.Fatalf("snippet round trip mismatch: %+v", round)
	}
}
