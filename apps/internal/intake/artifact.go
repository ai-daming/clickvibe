package intake

// Adapted from the former daemon internal/intake/artifact.go.

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

var errInvalidArtifact = errors.New("invalid artifact")

const (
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

// renderArtifact runs offline. The caller verifies the file name and supplies
// only a source image already authorized for this conversation.
func renderArtifact(name, content string, boxes []artifactBox, source []byte) (mime string, data []byte, err error) {
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".png" && ext != ".md" && ext != ".txt" && ext != ".html" {
		return "", nil, fmt.Errorf("%w: unsupported extension", errInvalidArtifact)
	}
	if ext == ".png" {
		data, err := renderAnnotatedPNG(boxes, source)
		if err != nil {
			return "", nil, err
		}
		return "image/png", data, nil
	}
	if len(source) > 0 {
		return "", nil, fmt.Errorf("%w: source not allowed for text artifacts", errInvalidArtifact)
	}
	if len(boxes) > 0 {
		return "", nil, fmt.Errorf("%w: boxes not allowed for text artifacts", errInvalidArtifact)
	}
	if strings.TrimSpace(content) == "" {
		return "", nil, fmt.Errorf("%w: empty content", errInvalidArtifact)
	}
	if len(content) > artifactMaxBytes {
		return "", nil, fmt.Errorf("%w: content exceeds max size", errInvalidArtifact)
	}
	if !utf8.ValidString(content) {
		return "", nil, fmt.Errorf("%w: content is not valid utf-8", errInvalidArtifact)
	}
	switch ext {
	case ".md":
		return "text/markdown", []byte(content), nil
	case ".txt":
		return "text/plain", []byte(content), nil
	}
	data, err = buildInteractiveHTML(content)
	if err != nil {
		return "", nil, err
	}
	return "text/html", data, nil
}

// renderAnnotatedPNG validates the model's normalized boxes and draws
// them, with an ordinal badge each, onto the authorized source image. A
// cited but unreadable source fails; with no source a clearly schematic
// canvas is drawn instead. The output is deterministic.
func renderAnnotatedPNG(boxes []artifactBox, source []byte) ([]byte, error) {
	if len(boxes) == 0 || len(boxes) > artifactMaxBoxes {
		return nil, fmt.Errorf("%w: artifact must carry between 1 and %d boxes", errInvalidArtifact, artifactMaxBoxes)
	}
	for _, b := range boxes {
		if b.X < 0 || b.Y < 0 || b.W <= 0 || b.H <= 0 ||
			b.X > artifactNormalized || b.Y > artifactNormalized ||
			b.W > artifactNormalized-b.X || b.H > artifactNormalized-b.Y {
			return nil, fmt.Errorf("%w: artifact box coordinates must be normalized integers within 0..%d", errInvalidArtifact, artifactNormalized)
		}
	}
	var canvas draw.Image
	if len(source) > 0 {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > artifactMaxImageDim || cfg.Height > artifactMaxImageDim || cfg.Width*cfg.Height > artifactMaxPixels {
			return nil, fmt.Errorf("%w: cited artifact source image is unreadable or oversized", errInvalidArtifact)
		}
		img, _, err := image.Decode(bytes.NewReader(source))
		if err != nil {
			return nil, fmt.Errorf("%w: cited artifact source image is unreadable", errInvalidArtifact)
		}
		canvas = image.NewRGBA(img.Bounds())
		draw.Draw(canvas, img.Bounds(), img, img.Bounds().Min, draw.Src)
	} else {
		canvas = schematicCanvas()
	}
	for i, b := range boxes {
		drawArtifactBox(canvas, b, i)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		return nil, fmt.Errorf("%w: annotated artifact could not be encoded", errInvalidArtifact)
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
