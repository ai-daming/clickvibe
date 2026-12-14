package intake

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

// PreparedArtifact mirrors MaterialRegistration so a built artifact can be
// registered through the existing materials path without conversion.
type PreparedArtifact struct {
	Name        string
	ContentType string
	ParentID    string
	Role        string
	State       string
	Locator     string
	OperationID string
	Data        []byte
}

const (
	artifactRole        = "artifact"
	artifactStateReady  = "ready"
	artifactMaxBytes    = 512 << 10
	artifactMaxBoxes    = 20
	artifactMaxImageDim = 8192
	artifactMaxPixels   = 1 << 24
	artifactNormalized  = 1000
)

type artifactBox struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type artifactBoxes struct {
	Boxes []artifactBox `json:"boxes"`
}

var artifactContentTypes = map[string]string{
	".md":   "text/markdown",
	".html": "text/html",
	".png":  "image/png",
}

// BuildArtifact turns one model-proposed artifact into a registrable
// material. source is the already-authorized image the model cited via
// SourceID (nil when it cited none); operationID is a stable, unique,
// whitespace-free caller id that is validated and returned unchanged.
// The build is offline, deterministic and never touches disk or network.
// Each artifact is validated independently: one invalid item never
// affects its batch.
func BuildArtifact(a intakeagent.Artifact, source []byte, operationID string) (PreparedArtifact, error) {
	if !validAttachmentName(a.Name) {
		return PreparedArtifact{}, fmt.Errorf("%w: artifact name is not a plain file name", ErrInvalid)
	}
	if !validReceiptMessageID(operationID) {
		return PreparedArtifact{}, fmt.Errorf("%w: artifact operation id must be stable, unique and free of whitespace", ErrInvalid)
	}
	if strings.TrimSpace(a.Description) == "" || utf8.RuneCountInString(a.Description) > maxIDLen {
		return PreparedArtifact{}, fmt.Errorf("%w: artifact description must be a nonblank summary", ErrInvalid)
	}
	if strings.TrimSpace(a.Content) == "" || len(a.Content) > artifactMaxBytes {
		return PreparedArtifact{}, fmt.Errorf("%w: artifact content must be nonblank and within the size limit", ErrInvalid)
	}
	if !utf8.ValidString(a.Content) {
		return PreparedArtifact{}, fmt.Errorf("%w: artifact content must be valid UTF-8", ErrInvalid)
	}
	want, ok := artifactContentTypes[strings.ToLower(filepath.Ext(a.Name))]
	if !ok || want != a.ContentType {
		return PreparedArtifact{}, fmt.Errorf("%w: artifact content type does not match its file extension", ErrInvalid)
	}
	var data []byte
	var err error
	switch a.ContentType {
	case "text/markdown":
		data = []byte(a.Content)
	case "text/html":
		data, err = buildInteractiveHTML(a.Content)
	case "image/png":
		if (a.SourceID != "") != (len(source) > 0) {
			return PreparedArtifact{}, fmt.Errorf("%w: annotated image must cite a registered source id together with that source, or neither", ErrInvalid)
		}
		data, err = renderAnnotatedPNG(a, source)
	default:
		return PreparedArtifact{}, fmt.Errorf("%w: unsupported artifact content type", ErrInvalid)
	}
	if err != nil {
		return PreparedArtifact{}, err
	}
	return PreparedArtifact{
		Name:        a.Name,
		ContentType: a.ContentType,
		ParentID:    a.SourceID,
		Role:        artifactRole,
		State:       artifactStateReady,
		Locator:     a.Description,
		OperationID: operationID,
		Data:        data,
	}, nil
}

// artifactAllow lists the rebuilt tags and their allowed attributes
// (every allowed tag may also carry id). Only fragment-internal anchors
// are accepted for href.
var artifactAllow = map[string][]string{
	"p": {}, "br": {}, "hr": {}, "h1": {}, "h2": {}, "h3": {}, "h4": {},
	"ul": {}, "ol": {}, "li": {}, "strong": {}, "em": {}, "code": {},
	"pre": {}, "blockquote": {},
	"table": {}, "thead": {}, "tbody": {}, "tr": {}, "th": {}, "td": {},
	"details": {}, "summary": {},
	"a": {"href"},
}

// artifactDangerous tags are dropped with their whole subtree.
var artifactDangerous = map[string]bool{
	"script": true, "style": true, "iframe": true, "object": true,
	"embed": true, "img": true, "video": true, "audio": true,
	"link": true, "meta": true, "form": true, "svg": true, "math": true,
}

// buildInteractiveHTML rebuilds the model fragment from a limited tag and
// attribute whitelist, wraps it in an offline, self-contained document
// with built-in styles, and never loads anything external. Parsing is
// streaming with encoding/xml in non-strict HTML-tolerant mode; a
// fragment that cannot be parsed or carries no visible text is rejected.
// The output is deterministic.
func buildInteractiveHTML(fragment string) ([]byte, error) {
	dec := xml.NewDecoder(strings.NewReader(fragment))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity
	var b strings.Builder
	// Emitted open tags; "" means a dropped wrapper whose children are
	// kept, "!" a void element whose auto-inserted end tag is swallowed.
	var open []string
	hasText := false
	fail := func() ([]byte, error) {
		return nil, fmt.Errorf("%w: html artifact fragment could not be parsed or has no visible text", ErrInvalid)
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail()
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			if artifactDangerous[name] {
				if err := dec.Skip(); err != nil {
					return fail()
				}
				continue
			}
			attrs, ok := allowedAttrs(name, t)
			if !ok {
				// Unknown tags are rebuilt as their children only;
				// nothing of the original tag survives.
				open = append(open, "")
				continue
			}
			b.WriteString("<" + name)
			for _, kv := range attrs {
				b.WriteString(" " + kv[0] + `="` + html.EscapeString(kv[1]) + `"`)
			}
			b.WriteString(">")
			if voidElement(name) {
				open = append(open, "!")
			} else {
				open = append(open, name)
			}
		case xml.EndElement:
			if len(open) == 0 {
				return fail()
			}
			top := open[len(open)-1]
			open = open[:len(open)-1]
			if top == "!" || top == "" {
				continue
			}
			b.WriteString("</" + top + ">")
		case xml.CharData:
			b.WriteString(html.EscapeString(string(t)))
			if strings.TrimSpace(string(t)) != "" {
				hasText = true
			}
		default:
			// comments, directives and processing instructions are dropped
		}
	}
	if len(open) > 0 {
		return fail()
	}
	if !hasText {
		return fail()
	}
	return []byte(artifactHTMLDocument(b.String())), nil
}

func voidElement(tag string) bool {
	return tag == "br" || tag == "hr"
}

func allowedAttrs(name string, t xml.StartElement) ([][2]string, bool) {
	want, ok := artifactAllow[name]
	if !ok {
		return nil, false
	}
	var attrs [][2]string
	for _, attr := range t.Attr {
		key := attr.Name.Local
		switch {
		case key == "id":
			attrs = append(attrs, [2]string{"id", attr.Value})
		case key == "href":
			if !strings.HasPrefix(attr.Value, "#") {
				continue
			}
			attrs = append(attrs, [2]string{"href", attr.Value})
		default:
			for _, w := range want {
				if key == w {
					attrs = append(attrs, [2]string{key, attr.Value})
					break
				}
			}
		}
	}
	return attrs, true
}

func artifactHTMLDocument(body string) string {
	return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ClickVibe 附件</title>
<style>
body{font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;margin:2rem auto;max-width:48rem;padding:0 1rem;line-height:1.6;color:#1f2328}
h1,h2,h3,h4{margin:1.2rem 0 .6rem}
a{color:#0969da}
pre,code{background:#f6f8fa;border-radius:4px;font-size:.95em}
pre{padding:.75rem;overflow:auto}
blockquote{border-left:3px solid #d0d7de;margin:0;padding-left:1rem;color:#57606a}
table{border-collapse:collapse}
th,td{border:1px solid #d0d7de;padding:.35rem .6rem}
details{border:1px solid #d0d7de;border-radius:6px;padding:.5rem .75rem;margin:.5rem 0}
summary{cursor:pointer;font-weight:600}
</style>
</head>
<body>
` + body + `
</body>
</html>`
}

// renderAnnotatedPNG validates the model's normalized boxes and draws
// them, with an ordinal badge each, onto the authorized source image. A
// cited but unreadable source fails; with no source a clearly schematic
// canvas is drawn instead (the legend and schematic marking live in the
// artifact description / reply body). The output is deterministic.
func renderAnnotatedPNG(a intakeagent.Artifact, source []byte) ([]byte, error) {
	var boxes artifactBoxes
	dec := json.NewDecoder(bytes.NewReader([]byte(a.Content)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&boxes); err != nil {
		return nil, fmt.Errorf("%w: artifact boxes are not a valid compact box list", ErrInvalid)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: artifact boxes must be a single JSON object", ErrInvalid)
	}
	if len(boxes.Boxes) == 0 || len(boxes.Boxes) > artifactMaxBoxes {
		return nil, fmt.Errorf("%w: artifact must carry between 1 and %d boxes", ErrInvalid, artifactMaxBoxes)
	}
	for _, b := range boxes.Boxes {
		if b.X < 0 || b.Y < 0 || b.W <= 0 || b.H <= 0 ||
			b.X > artifactNormalized || b.Y > artifactNormalized ||
			b.W > artifactNormalized-b.X || b.H > artifactNormalized-b.Y {
			return nil, fmt.Errorf("%w: artifact box coordinates must be normalized integers within 0..%d", ErrInvalid, artifactNormalized)
		}
	}
	var canvas draw.Image
	if len(source) > 0 {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > artifactMaxImageDim || cfg.Height > artifactMaxImageDim || cfg.Width*cfg.Height > artifactMaxPixels {
			return nil, fmt.Errorf("%w: cited artifact source image is unreadable or oversized", ErrInvalid)
		}
		img, _, err := image.Decode(bytes.NewReader(source))
		if err != nil {
			return nil, fmt.Errorf("%w: cited artifact source image is unreadable", ErrInvalid)
		}
		canvas = image.NewRGBA(img.Bounds())
		draw.Draw(canvas, img.Bounds(), img, img.Bounds().Min, draw.Src)
	} else {
		canvas = schematicCanvas()
	}
	for i, b := range boxes.Boxes {
		drawArtifactBox(canvas, b, i)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		return nil, fmt.Errorf("%w: annotated artifact could not be encoded", ErrInvalid)
	}
	return out.Bytes(), nil
}

var (
	artifactBoxColor   = color.RGBA{0xd1, 0x24, 0x2f, 0xff}
	artifactBadgeColor = color.RGBA{0x09, 0x69, 0xda, 0xff}
	artifactMarkColor  = color.RGBA{0xff, 0xff, 0xff, 0xff}
)

// artifactDigits holds a 3x5 dot matrix per digit so ordinal badges 1..20
// render as readable numbers without font rendering.
var artifactDigits = [10][5]string{
	{"111", "101", "101", "101", "111"}, // 0
	{"010", "110", "010", "010", "111"}, // 1
	{"111", "001", "111", "100", "111"}, // 2
	{"111", "001", "011", "001", "111"}, // 3
	{"101", "101", "111", "001", "001"}, // 4
	{"111", "100", "111", "001", "111"}, // 5
	{"111", "100", "111", "101", "111"}, // 6
	{"111", "001", "001", "010", "010"}, // 7
	{"111", "101", "111", "101", "111"}, // 8
	{"111", "101", "111", "001", "111"}, // 9
}

// schematicCanvas is a light grid so an image without an authorized
// source reads as a schematic, not a screenshot.
func schematicCanvas() draw.Image {
	const w, h = 1000, 625
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{0xff, 0xff, 0xff, 0xff}}, image.Point{}, draw.Src)
	grid := color.RGBA{0xd8, 0xde, 0xe4, 0xff}
	for x := 0; x <= w; x += 100 {
		draw.Draw(img, image.Rect(x, 0, x+1, h), &image.Uniform{grid}, image.Point{}, draw.Src)
	}
	for y := 0; y <= h; y += 100 {
		draw.Draw(img, image.Rect(0, y, w, y+1), &image.Uniform{grid}, image.Point{}, draw.Src)
	}
	return img
}

// drawArtifactBox maps the normalized box onto the canvas, strokes a
// high-contrast border and adds an ordinal badge holding the box number
// (1..20) as white dot-matrix digits. The badge sits just outside the
// box's top edge when that fits on the canvas, so it does not cover the
// marked object inside the box.
func drawArtifactBox(canvas draw.Image, b artifactBox, index int) {
	bx := canvas.Bounds()
	w, h := bx.Dx(), bx.Dy()
	x0 := b.X * w / artifactNormalized
	y0 := b.Y * h / artifactNormalized
	x1 := (b.X + b.W) * w / artifactNormalized
	y1 := (b.Y + b.H) * h / artifactNormalized
	const stroke = 4
	box := &image.Uniform{artifactBoxColor}
	for t := 0; t < stroke; t++ {
		draw.Draw(canvas, image.Rect(x0+t, y0+t, x1-t, y0+t+1), box, image.Point{}, draw.Src)
		draw.Draw(canvas, image.Rect(x0+t, y1-t-1, x1-t, y1-t), box, image.Point{}, draw.Src)
		draw.Draw(canvas, image.Rect(x0+t, y0+t, x0+t+1, y1-t), box, image.Point{}, draw.Src)
		draw.Draw(canvas, image.Rect(x1-t-1, y0+t, x1-t, y1-t), box, image.Point{}, draw.Src)
	}
	drawArtifactBadge(canvas, bx, x0, y0, index+1)
}

// drawArtifactBadge renders number (1..20) as a filled badge just above
// the box's top-left corner, clamped to stay on the canvas.
func drawArtifactBadge(canvas draw.Image, bounds image.Rectangle, x0, y0, number int) {
	const dot, pad, gap = 2, 2, 2
	digits := []byte(fmt.Sprintf("%d", number))
	badgeW := 2*pad + len(digits)*3*dot + (len(digits)-1)*gap
	badgeH := 2*pad + 5*dot
	px := x0
	py := y0 - badgeH
	if py < bounds.Min.Y {
		py = y0 // fall back onto the box border corner
	}
	if px+badgeW > bounds.Max.X {
		px = bounds.Max.X - badgeW
	}
	if px < bounds.Min.X {
		px = bounds.Min.X
	}
	draw.Draw(canvas, image.Rect(px, py, px+badgeW, py+badgeH), &image.Uniform{artifactBadgeColor}, image.Point{}, draw.Src)
	mark := &image.Uniform{artifactMarkColor}
	for i, d := range digits {
		ox := px + pad + i*(3*dot+gap)
		glyph := artifactDigits[d-'0']
		for r := 0; r < 5; r++ {
			for c := 0; c < 3; c++ {
				if glyph[r][c] == '1' {
					draw.Draw(canvas, image.Rect(ox+c*dot, py+pad+r*dot, ox+c*dot+dot, py+pad+r*dot+dot), mark, image.Point{}, draw.Src)
				}
			}
		}
	}
}
