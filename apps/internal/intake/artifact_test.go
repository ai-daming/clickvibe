package intake

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

// Adapted from the former daemon internal/intake/artifact_test.go.
func artifactPNGBytes(t *testing.T, w, h int) []byte {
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

func TestRenderArtifactText(t *testing.T) {
	md, data, err := renderArtifact("a.md", "# hi", nil, nil)
	if err != nil || md != "text/markdown" || string(data) != "# hi" {
		t.Fatalf("md: %v %q %q", err, md, data)
	}
	txt, data, err := renderArtifact("a.TXT", "hello", nil, nil)
	if err != nil || txt != "text/plain" || string(data) != "hello" {
		t.Fatalf("txt: %v %q %q", err, txt, data)
	}
}

func TestRenderArtifactHTML(t *testing.T) {
	mime, data, err := renderArtifact("a.html", "<p>hi</p>", nil, nil)
	if err != nil || mime != "text/html" {
		t.Fatalf("html: %v %q", err, mime)
	}
	out := string(data)
	if !strings.Contains(out, "hi") {
		t.Fatalf("missing content: %q", out)
	}
	// sanitizer basics: inline script text must not survive as a runnable element
	mime2, data2, err := renderArtifact("a.HTML", `<p onclick="x()">t</p><script>alert(1)</script>`, nil, nil)
	if err != nil || mime2 != "text/html" {
		t.Fatalf("html2: %v %q", err, mime2)
	}
	s := string(data2)
	if strings.Contains(s, "<script") || strings.Contains(s, "onclick") {
		t.Fatalf("sanitizer failed: %q", s)
	}
}

func TestRenderArtifactPNG(t *testing.T) {
	src := artifactPNGBytes(t, 400, 200)
	boxes := []artifactBox{{X: 100, Y: 150, W: 300, H: 200}}
	mime, data, err := renderArtifact("a.png", "", boxes, src)
	if err != nil {
		t.Fatalf("renderArtifact: %v", err)
	}
	if mime != "image/png" {
		t.Fatalf("mime = %q", mime)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 400 || b.Dy() != 200 {
		t.Fatalf("bounds = %v", b)
	}
	if got := color.RGBAModel.Convert(img.At(40, 50)); got != artifactBoxColor {
		t.Fatalf("border pixel (40,50) = %v", got)
	}
	want := color.RGBAModel.Convert(color.RGBA{0xf0, 0xf0, 0xf0, 0xff})
	if got := color.RGBAModel.Convert(img.At(100, 50)); got != want {
		t.Fatalf("interior pixel (100,50) = %v, want %v", got, want)
	}
	_, nilData1, err := renderArtifact("a.png", "", boxes, nil)
	if err != nil {
		t.Fatalf("nil source: %v", err)
	}
	_, nilData2, err := renderArtifact("a.png", "", boxes, nil)
	if err != nil {
		t.Fatalf("nil source: %v", err)
	}
	if !bytes.Equal(nilData1, nilData2) {
		t.Fatal("nil-source outputs differ")
	}
	img2, err := png.Decode(bytes.NewReader(nilData1))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if b := img2.Bounds(); b.Dx() != 1000 || b.Dy() != 625 {
		t.Fatalf("bounds = %v", b)
	}
}

func TestRenderArtifactFailures(t *testing.T) {
	src := artifactPNGBytes(t, 400, 200)
	cases := []struct {
		name, content string
		ext           string
		boxes         []artifactBox
		source        []byte
	}{
		{"x overflow", "", "png", []artifactBox{{X: 999, Y: 0, W: 2, H: 1}}, nil},
		{"nonpositive height", "", "png", []artifactBox{{X: 0, Y: 0, W: 1, H: 0}}, nil},
		{"too many boxes", "", "png", make([]artifactBox, 21), nil},
		{"int overflow", "", "png", []artifactBox{{X: 1, Y: 0, W: int(^uint(0) >> 1), H: 1}}, nil},
		{"html with source", "x", "html", nil, []byte{1}},
		{"html with boxes", "x", "html", []artifactBox{{X: 0, Y: 0, W: 1, H: 1}}, nil},
		{"invalid source png", "", "png", []artifactBox{{X: 1, Y: 1, W: 1, H: 1}}, []byte("notpng")},
		{"oversized source", "", "png", []artifactBox{{X: 1, Y: 1, W: 1, H: 1}}, artifactPNGBytes(t, 8193, 1)},
		{"invalid box", "", "png", []artifactBox{{X: -1, Y: 0, W: 1, H: 1}}, src},
		{"missing box", "", "png", nil, src},
		{"invalid utf8 text", string([]byte{0xff, 0xfe}), "md", nil, nil},
		{"blank text", "  ", "md", nil, nil},
		{"large text", strings.Repeat("a", 512<<10+1), "txt", nil, nil},
		{"text with boxes", "hi", "md", []artifactBox{{X: 0, Y: 0, W: 1, H: 1}}, nil},
		{"text with source", "hi", "md", nil, src},
		{"nonpng source", "", "png", []artifactBox{{X: 0, Y: 0, W: 1, H: 1}}, []byte("\x89GIF")},
		{"boxes on txt", "hi", "txt", []artifactBox{{X: 0, Y: 0, W: 1, H: 1}}, nil},
		{"unsupported ext", "hi", "docx", nil, nil},
	}
	for _, c := range cases {
		mime, data, err := renderArtifact("f."+c.ext, c.content, c.boxes, c.source)
		if !errors.Is(err, errInvalidArtifact) {
			t.Errorf("%s: expected invalid artifact error, got %v", c.name, err)
		}
		if mime != "" || data != nil {
			t.Errorf("%s: expected empty result", c.name)
		}
	}
}
