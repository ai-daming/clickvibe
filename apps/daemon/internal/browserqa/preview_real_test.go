package browserqa

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRealRenderPreview(t *testing.T) {
	if os.Getenv("BROWSER_QA_REAL_TEST") != "1" {
		t.Skip("set BROWSER_QA_REAL_TEST=1 with matching Playwright and Chromium installed")
	}
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)

	t.Run("renders an offline sanitized document", func(t *testing.T) {
		swatch := onePixelPNG(t, color.RGBA{R: 0xff, G: 0x80, B: 0x00, A: 0xff})
		html := []byte(`<!doctype html><html><head><meta charset="utf-8"><title>预览</title><style>
body{margin:0;background:#ffffff}
.hero{height:1400px;background:#2040ff}
.row{display:flex;align-items:flex-start}
.mark{width:80px;height:40px;background-image:url("data:image/png;base64,` + swatch + `")}
.zh{font-size:24px;line-height:40px;color:#111111}
</style></head><body><div class="hero"></div><div class="row"><div class="mark"></div><div class="zh">中文渲染预览</div></div></body></html>`)
		data, err := RenderPreview(t.Context(), html)
		if err != nil {
			t.Fatalf("render preview: %v", err)
		}
		img := decodePreviewPNG(t, data)
		bounds := img.Bounds()
		if bounds.Dx() != previewWidth || bounds.Dy() < 1400 || bounds.Dy() > 1500 {
			t.Fatalf("capture size %dx%d is outside the natural document bounds", bounds.Dx(), bounds.Dy())
		}
		expectPixel(t, img, 640, 700, color.RGBA{R: 0x20, G: 0x40, B: 0xff, A: 0xff})
		expectPixel(t, img, 40, 1420, color.RGBA{R: 0xff, G: 0x80, B: 0x00, A: 0xff})
		if !hasDarkPixel(img, image.Rect(82, 1400, 600, 1440)) {
			t.Fatal("Chinese text did not render as dark pixels next to the data-image swatch")
		}
	})

	t.Run("captures viewport-relative heights without re-resolving vh", func(t *testing.T) {
		// The document is laid out at the floor viewport first, so 100vh is
		// 720px here and the natural height is 820px. Resizing the viewport
		// to 820 before capturing would re-resolve 100vh to 820px and push
		// the footer below the fold, silently cropping it. The capture must
		// keep the measured layout: 1280x820 with the footer visible.
		html := []byte(`<!doctype html><html><head><meta charset="utf-8"><style>
body{margin:0}
main{height:100vh;background:#eeeeee}
footer{height:100px;background:orange}
</style></head><body><main></main><footer></footer></body></html>`)
		data, err := RenderPreview(t.Context(), html)
		if err != nil {
			t.Fatalf("render preview: %v", err)
		}
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode capture: %v", err)
		}
		if config.Width != 1280 || config.Height != 820 {
			t.Fatalf("capture is %dx%d, want 1280x820 with the footer intact", config.Width, config.Height)
		}
		img := decodePreviewPNG(t, data)
		expectPixel(t, img, 500, 770, color.RGBA{R: 0xff, G: 0xa5, B: 0x00, A: 0xff})
	})

	t.Run("rejects an over-tall document instead of cropping silently", func(t *testing.T) {
		html := []byte(`<style>body{margin:0}.t{height:9000px;background:#3060ff}</style><div class="t"></div>`)
		_, err := RenderPreview(t.Context(), html)
		if !errors.Is(err, errHeightOverLimit) ||
			!strings.Contains(err.Error(), "4000") ||
			!strings.Contains(err.Error(), "sections") ||
			strings.Contains(err.Error(), "\n") {
			t.Fatalf("over-tall document error = %v", err)
		}
	})

	t.Run("keeps a short document at the floor viewport", func(t *testing.T) {
		html := []byte(`<style>body{margin:0}p{height:120px;background:#3060ff}</style><p>短文档</p>`)
		data, err := RenderPreview(t.Context(), html)
		if err != nil {
			t.Fatalf("render preview: %v", err)
		}
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode capture: %v", err)
		}
		if config.Width != previewWidth || config.Height != 720 {
			t.Fatalf("short capture is %dx%d, want %dx720", config.Width, config.Height, previewWidth)
		}
	})

	t.Run("does not execute document scripts", func(t *testing.T) {
		// If the script ran, the document would grow past the capture height
		// and RenderPreview would reject it; a clean short capture proves the
		// script never executed.
		html := []byte(`<!doctype html><html><head><meta charset="utf-8"><style>body{margin:0}p{height:300px}</style></head>
<body><p>无脚本</p><script>document.body.style.height='9000px';</script></body></html>`)
		data, err := RenderPreview(t.Context(), html)
		if err != nil {
			t.Fatalf("render preview: %v", err)
		}
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode capture: %v", err)
		}
		if config.Height >= previewMaxHeight {
			t.Fatalf("scripted height took effect: capture is %dpx tall", config.Height)
		}
	})

	t.Run("refuses every network request including loopback", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var hits atomic.Int64
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		})}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		target := "http://" + listener.Addr().String() + "/blocked.png"
		html := []byte(`<style>body{margin:0}p{height:300px;background:#123456}</style><p>本地资源被拒</p><img src="` + target + `" width="50" height="50" alt="">`)
		data, err := RenderPreview(t.Context(), html)
		if err != nil {
			t.Fatalf("render preview: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("loopback server received %d requests", hits.Load())
		}
		if _, err := png.DecodeConfig(bytes.NewReader(data)); err != nil {
			t.Fatalf("capture is not a PNG: %v", err)
		}
	})

	t.Run("cancels an in-flight render and cleans up", func(t *testing.T) {
		html := []byte(`<style>body{margin:0}.t{height:4000px;background:#3060ff}</style><div class="t"></div>`)
		ctx, cancel := context.WithCancelCause(context.Background())
		type outcome struct {
			png []byte
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			data, err := RenderPreview(ctx, html)
			done <- outcome{data, err}
		}()
		pids := waitForPreviewChromium(t, temp)
		cancel(errors.New("private-fixture-stop-render-secret"))
		select {
		case out := <-done:
			if !errors.Is(out.err, context.Canceled) ||
				strings.Contains(errText(out.err), "private-fixture-stop-render-secret") ||
				strings.Contains(errText(out.err), "\n") {
				t.Fatalf("cancelled render error = %v", out.err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("render did not observe cancellation")
		}
		for _, pid := range pids {
			waitProcessExit(t, pid)
		}
		if left := scanPreviewChromium(t, temp); len(left) != 0 {
			t.Fatalf("Chromium was left running after RenderPreview returned: %v", left)
		}
		requireCleanRuns(t)
	})

	t.Run("reports a missing playwright runtime through the fallback path", func(t *testing.T) {
		t.Setenv("BROWSER_QA_PLAYWRIGHT_DIR", "")
		t.Setenv("HOME", t.TempDir())
		_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
		if !errors.Is(err, errPlaywrightConfig) || !strings.Contains(err.Error(), "not configured") ||
			strings.Contains(err.Error(), "\n") {
			t.Fatalf("missing runtime error = %v", err)
		}
		requireCleanRuns(t)
	})

	t.Run("rejects a mismatched playwright version", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "package.json"),
			[]byte(`{"name":"playwright","version":"9.9.9"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BROWSER_QA_PLAYWRIGHT_DIR", dir)
		_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
		if !errors.Is(err, errPlaywrightVersion) || !strings.Contains(err.Error(), "version mismatch") ||
			strings.Contains(err.Error(), "\n") {
			t.Fatalf("version mismatch error = %v", err)
		}
		requireCleanRuns(t)
	})

	t.Run("uses the HOME fallback end to end for a real render", func(t *testing.T) {
		real, err := filepath.EvalSymlinks(resolvePlaywrightDir())
		if err != nil {
			t.Fatalf("resolve installed playwright module: %v", err)
		}
		if os.Getenv("PLAYWRIGHT_BROWSERS_PATH") == "" {
			cache, err := os.UserCacheDir()
			if err != nil {
				t.Fatalf("locate browser cache: %v", err)
			}
			t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(cache, "ms-playwright"))
		}
		fake := t.TempDir()
		modules := filepath.Join(fake, ".local/share/clickvibe-browser-qa/node_modules")
		if err := os.MkdirAll(modules, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, filepath.Join(modules, "playwright")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", fake)
		t.Setenv("BROWSER_QA_PLAYWRIGHT_DIR", "")
		data, err := RenderPreview(t.Context(), []byte(`<style>body{margin:0}p{height:120px}</style><p>回退目录</p>`))
		if err != nil {
			t.Fatalf("fallback render: %v", err)
		}
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode fallback capture: %v", err)
		}
		if config.Width != previewWidth {
			t.Fatalf("fallback capture is %dpx wide, want %d", config.Width, previewWidth)
		}
		requireCleanRuns(t)
	})
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func scanPreviewChromium(t *testing.T, root string) []int {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "ps", "-ww", "-axo", "pid=,args=").Output()
	if err != nil {
		t.Fatalf("inspect Chromium processes: %v", err)
	}
	var pids []int
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "--user-data-dir="+root+"/clickvibe-preview-") {
			pid, err := strconv.Atoi(strings.Fields(line)[0])
			if err != nil {
				t.Fatal(err)
			}
			pids = append(pids, pid)
		}
	}
	return pids
}

func waitForPreviewChromium(t *testing.T, root string) []int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if pids := scanPreviewChromium(t, root); len(pids) != 0 {
			return pids
		}
		if time.Now().After(deadline) {
			t.Fatal("Chromium did not start for the render preview")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func onePixelPNG(t *testing.T, c color.RGBA) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func decodePreviewPNG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode render preview PNG: %v", err)
	}
	return img
}

func expectPixel(t *testing.T, img image.Image, x, y int, want color.RGBA) {
	t.Helper()
	r, g, b, a := img.At(x, y).RGBA()
	got := color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
	if maxDiff(got, want) > 2 {
		t.Fatalf("pixel (%d,%d) = %#v, want %#v", x, y, got, want)
	}
}

func maxDiff(a, b color.RGBA) uint8 {
	diff := func(x, y uint8) uint8 {
		if x > y {
			return x - y
		}
		return y - x
	}
	return max(diff(a.R, b.R), diff(a.G, b.G), diff(a.B, b.B), diff(a.A, b.A))
}

func hasDarkPixel(img image.Image, rect image.Rectangle) bool {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			if r < 25700 && g < 25700 && b < 25700 {
				return true
			}
		}
	}
	return false
}
