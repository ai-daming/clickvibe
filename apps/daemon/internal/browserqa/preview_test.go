package browserqa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// isolateTemp gives the test its own TMPDIR so run-directory cleanup checks
// only scan this test's directories, never another task's.
func isolateTemp(t *testing.T) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
}

// installStubNode replaces node with a shell stub so the plumbing can be
// exercised without a browser. The stub runs with the render directory as
// its working directory, like the real Playwright launcher does. The stub
// PATH keeps /usr/bin:/bin so the stub itself can use cat, head and sleep.
func installStubNode(t *testing.T, script string) {
	t.Helper()
	isolateTemp(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
}

func requireCleanRuns(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "clickvibe-preview-") {
			left = append(left, entry.Name())
		}
	}
	if len(left) != 0 {
		t.Fatalf("render preview left run directories: %v", left)
	}
}

// solidPreviewPNG encodes a uniform, valid PNG of the given capture size and
// returns it along with its shell printf octal escapes for the stub.
func solidPreviewPNG(t *testing.T, width, height int) ([]byte, string) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, b := range buf.Bytes() {
		fmt.Fprintf(&out, "\\%03o", b)
	}
	return buf.Bytes(), out.String()
}

func TestRenderPreviewReturnsCancelledBeforeStarting(t *testing.T) {
	installStubNode(t, "/bin/sleep 30") // A start would hang this test; cancellation must win.
	cause := errors.New("private-fixture-cancel-secret")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	_, err := RenderPreview(ctx, []byte("<p>预览</p>"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled render error is not context.Canceled: %v", err)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "render preview: ") ||
		strings.Contains(err.Error(), "private-fixture-cancel-secret") ||
		strings.Contains(err.Error(), "\n") {
		t.Fatalf("pre-cancelled render error = %v", err)
	}
	requireCleanRuns(t)
}

func TestRenderPreviewRequiresNodeRuntime(t *testing.T) {
	isolateTemp(t)
	t.Setenv("PATH", t.TempDir())
	_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if !errors.Is(err, errNodeMissing) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("missing runtime error = %v", err)
	}
	requireCleanRuns(t)
}

func TestRenderPreviewMapsFixedRendererCodes(t *testing.T) {
	cases := []struct {
		code string
		want error
		text string
	}{
		{"config", errPlaywrightConfig, "playwright is not configured"},
		{"version", errPlaywrightVersion, "playwright version mismatch"},
		{"launch", errRendererFailed, "renderer failed"},
		{"height", errHeightOverLimit, "4000px"},
		{"timeout", errRenderTimeout, "timed out"},
		{"screenshot", errScreenshotFailed, "screenshot failed"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			installStubNode(t, `cat > /dev/null
printf '`+tc.code+`'
exit 1`)
			_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) ||
				strings.Contains(err.Error(), "\n") {
				t.Fatalf("code %s error = %v, want %v containing %q", tc.code, err, tc.want, tc.text)
			}
			requireCleanRuns(t)
		})
	}
}

func TestRenderPreviewRedactsUnknownRendererOutput(t *testing.T) {
	t.Setenv("FIXTURE_SECRET", "private-fixture-value")
	installStubNode(t, `cat > /dev/null
printf 'boom\ntoken=private-fixture-value\n/usr/local/secret/path'
exit 1`)
	_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if !errors.Is(err, errRendererFailed) || !strings.HasSuffix(err.Error(), "renderer failed") ||
		strings.Contains(err.Error(), "private-fixture-value") ||
		strings.Contains(err.Error(), "secret") ||
		strings.Contains(err.Error(), "\n") {
		t.Fatalf("unknown renderer failure error = %v", err)
	}
	requireCleanRuns(t)
}

func TestRenderPreviewRejectsMissingScreenshot(t *testing.T) {
	installStubNode(t, `cat > /dev/null
printf 'ok'`)
	_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if !errors.Is(err, errScreenshotFailed) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("missing screenshot error = %v", err)
	}
	requireCleanRuns(t)
}

func TestRenderPreviewRejectsUndecodableScreenshot(t *testing.T) {
	installStubNode(t, `cat > /dev/null
printf '\211PNG\r\n\032\n' > preview.png
printf 'ok'`)
	_, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if !errors.Is(err, errScreenshotFailed) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("undecodable screenshot error = %v", err)
	}
	requireCleanRuns(t)
}

func TestRenderPreviewRejectsOversizedScreenshot(t *testing.T) {
	installStubNode(t, `cat > /dev/null
printf '\211PNG\r\n\032\n' > preview.png
head -c 9000000 </dev/zero >> preview.png
printf 'ok'`)
	png, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if !errors.Is(err, errPNGTooLarge) || png != nil ||
		!strings.Contains(err.Error(), "too large") ||
		strings.Contains(err.Error(), "\n") {
		t.Fatalf("oversized screenshot error = %v, png = %d bytes", err, len(png))
	}
	requireCleanRuns(t)
}

func TestRenderPreviewReturnsRendererPNG(t *testing.T) {
	want, octal := solidPreviewPNG(t, previewWidth, 720)
	installStubNode(t, `cat > /dev/null
printf '`+octal+`' > preview.png
printf 'ok'`)
	png, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if err != nil || !bytes.Equal(png, want) {
		t.Fatalf("render png error = %v, len = %d, want %d", err, len(png), len(want))
	}
	requireCleanRuns(t)
}

func TestRenderPreviewRejectsScreenshotOutsideCaptureBounds(t *testing.T) {
	_, octal := solidPreviewPNG(t, 640, 360)
	installStubNode(t, `cat > /dev/null
printf '`+octal+`' > preview.png
printf 'ok'
printf 'file:///private/fixture/secret-screenshot-path.png' >&2`)
	png, err := RenderPreview(t.Context(), []byte("<p>预览</p>"))
	if !errors.Is(err, errScreenshotFailed) || png != nil ||
		strings.Contains(err.Error(), "secret-screenshot-path") ||
		strings.Contains(err.Error(), "\n") {
		t.Fatalf("wrong-capture-size error = %v, png = %d bytes", err, len(png))
	}
	requireCleanRuns(t)
}

func TestRenderPreviewCancelsRunningRenderer(t *testing.T) {
	installStubNode(t, `cat > /dev/null
/bin/sleep 30`)
	cause := errors.New("private-fixture-deadline-secret")
	ctx, cancel := context.WithTimeoutCause(t.Context(), 300*time.Millisecond, cause)
	defer cancel()
	start := time.Now()
	_, err := RenderPreview(ctx, []byte("<p>预览</p>"))
	if !errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(err.Error(), "private-fixture-deadline-secret") ||
		strings.Contains(err.Error(), "\n") || time.Since(start) > 20*time.Second {
		t.Fatalf("deadline render error = %v after %s", err, time.Since(start))
	}
	requireCleanRuns(t)
}

func TestResolvePlaywrightDirPrefersExplicitSetting(t *testing.T) {
	isolateTemp(t)
	home := t.TempDir()
	fallback := filepath.Join(home, ".local/share/clickvibe-browser-qa/node_modules/playwright")
	explicit := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BROWSER_QA_PLAYWRIGHT_DIR", explicit)
	if got := resolvePlaywrightDir(); got != explicit {
		t.Fatalf("explicit setting lost: %q", got)
	}
	t.Setenv("BROWSER_QA_PLAYWRIGHT_DIR", "")
	if got := resolvePlaywrightDir(); got != fallback {
		t.Fatalf("fallback dir = %q, want %q", got, fallback)
	}
}
