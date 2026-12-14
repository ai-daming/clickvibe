package intake

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	png "image/png"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{0xf0, 0xf0, 0xf0, 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBuildArtifactMarkdown(t *testing.T) {
	got, err := BuildArtifact(intakeagent.Artifact{
		Name: "规则.md", ContentType: "text/markdown", SourceID: "mat_1",
		Description: "复杂规则说明", Content: "# 规则\n\n- 第一条",
	}, nil, "op-1")
	if err != nil {
		t.Fatal(err)
	}
	want := PreparedArtifact{
		Name: "规则.md", ContentType: "text/markdown", ParentID: "mat_1",
		Role: "artifact", State: "ready", Locator: "复杂规则说明",
		OperationID: "op-1", Data: []byte("# 规则\n\n- 第一条"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestBuildArtifactHTMLInteractive(t *testing.T) {
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "路径.html", ContentType: "text/html",
		Description: "离线交互说明",
		Content:     `<details><summary>第一步</summary><p>点击 <a href="#step2">下一步</a></p></details><p id="step2">第二步：确认提交</p><script>alert(1)</script><a href="https://evil.example">x</a>`,
	}, nil, "op-2")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(out.Data)
	for _, want := range []string{"<details>", "<summary>第一步</summary>", `<a href="#step2">`, `<p id="step2">第二步：确认提交</p>`, "<style>"} {
		if !strings.Contains(doc, want) {
			t.Fatalf("html misses %q:\n%s", want, doc)
		}
	}
	for _, banned := range []string{"<script", "evil.example", "src=\"http", "base64"} {
		if strings.Contains(doc, banned) {
			t.Fatalf("html must not contain %q:\n%s", banned, doc)
		}
	}
	again, err := BuildArtifact(intakeagent.Artifact{
		Name: "路径.html", ContentType: "text/html", Description: "离线交互说明",
		Content: `<details><summary>第一步</summary><p>点击 <a href="#step2">下一步</a></p></details><p id="step2">第二步：确认提交</p><script>alert(1)</script><a href="https://evil.example">x</a>`,
	}, nil, "op-2")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Data, again.Data) {
		t.Fatal("html build must be reproducible")
	}
}

func TestBuildArtifactHTMLWithoutVisibleTextFails(t *testing.T) {
	for _, content := range []string{`<script>alert(1)</script>`, `<div style="color:red"></div>`, "<!-- comment -->"} {
		if _, err := BuildArtifact(intakeagent.Artifact{
			Name: "空.html", ContentType: "text/html", Description: "d", Content: content,
		}, nil, "op"); err == nil {
			t.Fatalf("html fragment %q without visible text must fail", content)
		}
	}
}

func TestBuildArtifactSourceBinding(t *testing.T) {
	pngBox := `{"boxes":[{"x":1,"y":1,"w":2,"h":2}]}`
	if _, err := BuildArtifact(intakeagent.Artifact{
		Name: "标注.png", ContentType: "image/png", SourceID: "mat_1", Description: "d", Content: pngBox,
	}, nil, "op"); err == nil {
		t.Fatal("png citing a source id requires the authorized source bytes")
	}
	if _, err := BuildArtifact(intakeagent.Artifact{
		Name: "标注.png", ContentType: "image/png", Description: "d", Content: pngBox,
	}, pngBytes(t, 50, 50), "op"); err == nil {
		t.Fatal("png source bytes without a cited source id must fail")
	}
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "路径.html", ContentType: "text/html", SourceID: "mat_1", Description: "d", Content: "<p>正文</p>",
	}, nil, "op")
	if err != nil || out.ParentID != "mat_1" {
		t.Fatalf("html may cite a prior material without source bytes: %v %+v", err, out)
	}
	out, err = BuildArtifact(intakeagent.Artifact{
		Name: "规则.md", ContentType: "text/markdown", SourceID: "mat_1", Description: "d", Content: "# r",
	}, nil, "op")
	if err != nil || out.ParentID != "mat_1" {
		t.Fatalf("markdown may cite a prior material without source bytes: %v %+v", err, out)
	}
}

func TestBuildArtifactPNGDrawsBoxesOnSource(t *testing.T) {
	src := pngBytes(t, 400, 200)
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "标注.png", ContentType: "image/png", SourceID: "mat_1",
		Description: "实测标注",
		Content:     `{"boxes":[{"x":100,"y":150,"w":300,"h":200}]}`,
	}, src, "op-3")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out.Data))
	if err != nil {
		t.Fatalf("output not a decodable png: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 400 || b.Dy() != 200 {
		t.Fatalf("output must keep source size, got %dx%d", b.Dx(), b.Dy())
	}
	// Box maps to x 40..160, y 30..70 in a 400x200 image; the left border
	// must carry the highlight color, the untouched interior must not.
	if got := img.At(40, 50); got == (color.RGBA{0xf0, 0xf0, 0xf0, 0xff}) {
		t.Fatalf("box border not drawn at (40,50): %v", got)
	}
	if got := img.At(100, 50); got != (color.RGBA{0xf0, 0xf0, 0xf0, 0xff}) {
		t.Fatalf("box interior unexpectedly drawn at (100,50): %v", got)
	}
}

func TestBuildArtifactPNGReproducibleAndVersioned(t *testing.T) {
	src := pngBytes(t, 100, 100)
	a := intakeagent.Artifact{Name: "标注.png", ContentType: "image/png", SourceID: "m", Description: "d", Content: `{"boxes":[{"x":10,"y":10,"w":50,"h":50}]}`}
	first, err := BuildArtifact(a, src, "op-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildArtifact(a, src, "op-a")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Data, second.Data) {
		t.Fatal("same inputs must reproduce identical bytes")
	}
	v2 := a
	v2.Content = `{"boxes":[{"x":20,"y":20,"w":50,"h":50}]}`
	other, err := BuildArtifact(v2, src, "op-b")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.Data, other.Data) {
		t.Fatal("two versions must differ")
	}
	if first.OperationID != "op-a" || other.OperationID != "op-b" {
		t.Fatal("operation ids must be preserved per version")
	}
}

func TestBuildArtifactPNGWithoutSourceMarksSchematic(t *testing.T) {
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "示意.png", ContentType: "image/png",
		Description: "示意简图，非实测",
		Content:     `{"boxes":[{"x":0,"y":0,"w":500,"h":1000}]}`,
	}, nil, "op-4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(out.Data)); err != nil {
		t.Fatalf("schematic not a decodable png: %v", err)
	}
}

func TestBuildArtifactSourceUnreadableFails(t *testing.T) {
	_, err := BuildArtifact(intakeagent.Artifact{
		Name: "标注.png", ContentType: "image/png", SourceID: "mat_1",
		Description: "d", Content: `{"boxes":[{"x":1,"y":1,"w":2,"h":2}]}`,
	}, []byte("not an image"), "op-5")
	if err == nil {
		t.Fatal("unreadable authorized source must fail, not fabricate")
	}
}

func TestBuildArtifactInvalidKeepsOthers(t *testing.T) {
	items := []intakeagent.Artifact{
		{Name: "ok.md", ContentType: "text/markdown", Description: "d", Content: "hello"},
		{Name: "../escape.md", ContentType: "text/markdown", Description: "d", Content: "x"},
		{Name: "bad.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[]}`},
		{Name: "mismatch.png", ContentType: "image/png", Description: "d", Content: "text"},
	}
	prepared := make([]PreparedArtifact, 0, len(items))
	failed := 0
	for _, a := range items {
		got, err := BuildArtifact(a, nil, "op")
		if err != nil {
			failed++
			continue
		}
		prepared = append(prepared, got)
	}
	if failed != 3 || len(prepared) != 1 || prepared[0].Name != "ok.md" {
		t.Fatalf("invalid items must fail independently: prepared=%d failed=%d", len(prepared), failed)
	}
}

func TestBuildArtifactRejects(t *testing.T) {
	cases := []struct {
		name string
		a    intakeagent.Artifact
		src  []byte
		op   string
	}{
		{"empty name", intakeagent.Artifact{ContentType: "text/markdown", Description: "d", Content: "x"}, nil, "op"},
		{"blank content", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: "  \n\t "}, nil, "op"},
		{"empty content", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d"}, nil, "op"},
		{"empty description", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Content: "x"}, nil, "op"},
		{"type mismatch", intakeagent.Artifact{Name: "a.md", ContentType: "text/html", Description: "d", Content: "x"}, nil, "op"},
		{"unsupported type", intakeagent.Artifact{Name: "a.exe", ContentType: "application/exe", Description: "d", Content: "x"}, nil, "op"},
		{"invalid utf8", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: string([]byte{0xff})}, nil, "op"},
		{"oversize", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: strings.Repeat("x", 1<<20)}, nil, "op"},
		{"blank operation id", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: "x"}, nil, " "},
		{"whitespace operation id", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: "x"}, nil, "op 1"},
		{"long operation id", intakeagent.Artifact{Name: "a.md", ContentType: "text/markdown", Description: "d", Content: "x"}, nil, strings.Repeat("o", 300)},
		{"boxes over range", intakeagent.Artifact{Name: "a.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[{"x":900,"y":0,"w":200,"h":10}]}`}, nil, "op"},
		{"boxes negative", intakeagent.Artifact{Name: "a.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[{"x":-1,"y":0,"w":10,"h":10}]}`}, nil, "op"},
		{"boxes too many", intakeagent.Artifact{Name: "a.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[` + strings.Repeat(`{"x":1,"y":1,"w":2,"h":2},`, 25) + `{"x":1,"y":1,"w":2,"h":2}]}`}, nil, "op"},
		{"coordinate overflow", intakeagent.Artifact{Name: "a.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[{"x":9223372036854775800,"y":0,"w":9,"h":1}]}`}, nil, "op"},
		{"trailing json", intakeagent.Artifact{Name: "a.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[{"x":1,"y":1,"w":2,"h":2}]} {"x":1}`}, nil, "op"},
		{"trailing bracket", intakeagent.Artifact{Name: "a.png", ContentType: "image/png", Description: "d", Content: `{"boxes":[{"x":1,"y":1,"w":2,"h":2}]}]`}, nil, "op"},
	}
	for _, c := range cases {
		if _, err := BuildArtifact(c.a, c.src, c.op); err == nil {
			t.Fatalf("%s: expected error", c.name)
		}
	}
}

func TestApplyArtifactReceiptTransitions(t *testing.T) {
	cases := []struct {
		name                      string
		state, msgID, dState, dID string
		wantState, wantMsgID      string
		wantErr                   bool
	}{
		{"initial delivered", "", "", ArtifactDelivered, "m1", ArtifactDelivered, "m1", false},
		{"initial failed", "", "", ArtifactFailed, "", ArtifactFailed, "", false},
		{"initial unknown", "", "", ArtifactUnknown, "", ArtifactUnknown, "", false},
		{"failed receipt on unknown with message id", ArtifactUnknown, "m0", ArtifactFailed, "", ArtifactUnknown, "m0", true},
		{"delivered idempotent", ArtifactDelivered, "m1", ArtifactDelivered, "m1", ArtifactDelivered, "m1", false},
		{"delivered new id", ArtifactDelivered, "m1", ArtifactDelivered, "m2", ArtifactDelivered, "m1", true},
		{"delivered no regression", ArtifactDelivered, "m1", ArtifactFailed, "", ArtifactDelivered, "m1", true},
		{"delivered no unknown", ArtifactDelivered, "m1", ArtifactUnknown, "", ArtifactDelivered, "m1", true},
		{"failed then delivered", ArtifactFailed, "", ArtifactDelivered, "m2", ArtifactDelivered, "m2", false},
		{"failed then unknown", ArtifactFailed, "", ArtifactUnknown, "", ArtifactUnknown, "", false},
		{"failed idempotent", ArtifactFailed, "", ArtifactFailed, "", ArtifactFailed, "", false},
		{"unknown settles delivered", ArtifactUnknown, "", ArtifactDelivered, "m3", ArtifactDelivered, "m3", false},
		{"unknown settles failed", ArtifactUnknown, "", ArtifactFailed, "", ArtifactFailed, "", false},
		{"unknown idempotent", ArtifactUnknown, "", ArtifactUnknown, "", ArtifactUnknown, "", false},
		{"delivered requires id", ArtifactFailed, "", ArtifactDelivered, " ", ArtifactFailed, "", true},
		{"failed must not carry id", ArtifactPending, "", ArtifactFailed, "m1", ArtifactPending, "", true},
		{"unknown must not carry id", ArtifactPending, "", ArtifactUnknown, "m1", ArtifactPending, "", true},
		{"bogus delivery state", ArtifactPending, "", "sent", "", ArtifactPending, "", true},
		{"bogus current state", "corrupt", "", ArtifactDelivered, "m1", "corrupt", "", true},
	}
	for _, c := range cases {
		state, msgID, err := ApplyArtifactReceipt(c.state, c.msgID, c.dState, c.dID)
		if c.wantErr {
			if err == nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s: want ErrInvalid, got %v", c.name, err)
			}
			if state != c.wantState || msgID != c.wantMsgID {
				t.Fatalf("%s: error must not change values, got %q/%q", c.name, state, msgID)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if state != c.wantState || msgID != c.wantMsgID {
			t.Fatalf("%s: got %q/%q want %q/%q", c.name, state, msgID, c.wantState, c.wantMsgID)
		}
	}
}

func TestArtifactReceiptConstants(t *testing.T) {
	for name, want := range map[string]string{
		ArtifactPending: "pending", ArtifactDelivered: "delivered",
		ArtifactFailed: "failed", ArtifactUnknown: "unknown",
	} {
		if name != want {
			t.Fatalf("constant %q must equal %q", name, want)
		}
	}
}

func TestArtifactReceiptSurvivesRestartPerArtifact(t *testing.T) {
	type row struct {
		State     string `json:"state"`
		MessageID string `json:"message_id"`
	}
	rows := map[string]row{
		"art_a": {State: ArtifactDelivered, MessageID: "m1"},
		"art_b": {State: ArtifactUnknown},
	}
	blob, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded map[string]row
	if err := json.Unmarshal(blob, &reloaded); err != nil {
		t.Fatal(err)
	}
	// art_a is delivered: a repeated delivered receipt is idempotent and a
	// regression fails; art_b settles independently.
	if s, m, err := ApplyArtifactReceipt(reloaded["art_a"].State, reloaded["art_a"].MessageID, ArtifactDelivered, "m1"); err != nil || s != ArtifactDelivered || m != "m1" {
		t.Fatalf("art_a: %v %q %q", err, s, m)
	}
	if _, _, err := ApplyArtifactReceipt(reloaded["art_a"].State, reloaded["art_a"].MessageID, ArtifactFailed, ""); err == nil {
		t.Fatal("art_a regression must fail")
	}
	s, m, err := ApplyArtifactReceipt(reloaded["art_b"].State, reloaded["art_b"].MessageID, ArtifactDelivered, "m2")
	if err != nil || s != ArtifactDelivered || m != "m2" {
		t.Fatalf("art_b: %v %q %q", err, s, m)
	}
	if reloaded["art_a"].State != ArtifactDelivered {
		t.Fatal("reload map must stay untouched")
	}
}
