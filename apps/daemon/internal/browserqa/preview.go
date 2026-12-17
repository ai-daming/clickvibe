package browserqa

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed preview.cjs
var previewSource string

const (
	// The capture is a fixed desktop canvas: 1280px wide, the natural
	// document height clamped between a 720px floor and a 4000px ceiling.
	// A document taller than the ceiling is rejected, not cropped.
	previewWidth     = 1280
	previewMaxHeight = 4000
	renderTimeout    = 45 * time.Second
	pngLimit         = 8 << 20
)

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// Fixed, short causes for render preview failures. They go straight into
// model feedback and user messages, so they never carry Node stderr,
// document content, paths or any other untrusted raw text.
var (
	errNodeMissing       = errors.New("render preview: Node.js is required")
	errPlaywrightConfig  = errors.New("render preview: playwright is not configured for render preview")
	errPlaywrightVersion = errors.New("render preview: playwright version mismatch")
	errHeightOverLimit   = errors.New("render preview: document exceeds the 4000px capture height; split the document into sections")
	errScreenshotFailed  = errors.New("render preview: screenshot failed")
	errPNGTooLarge       = errors.New("render preview: screenshot is too large")
	errRendererFailed    = errors.New("render preview: renderer failed")
)

var (
	errRenderTimeout   = fmt.Errorf("render preview: render timed out: %w", context.DeadlineExceeded)
	errRenderCancelled = fmt.Errorf("render preview: cancelled: %w", context.Canceled)
)

type previewPayload struct {
	Version   string `json:"version"`
	Width     int    `json:"width"`
	MaxHeight int    `json:"maxHeight"`
	HTML      string `json:"html"`
}

// rendererCode maps the fixed status code the renderer prints on stdout to
// its fixed cause. Anything else is untrusted and collapses to the generic
// renderer failure.
func rendererCode(code string) error {
	switch code {
	case "ok":
		return nil
	case "config":
		return errPlaywrightConfig
	case "version":
		return errPlaywrightVersion
	case "height":
		return errHeightOverLimit
	case "timeout":
		return errRenderTimeout
	case "screenshot":
		return errScreenshotFailed
	default:
		return errRendererFailed
	}
}

// resolvePlaywrightDir returns the installed playwright module directory:
// an explicit BROWSER_QA_PLAYWRIGHT_DIR wins, otherwise the per-user
// fallback under $HOME is used.
func resolvePlaywrightDir() string {
	if dir := strings.TrimSpace(os.Getenv("BROWSER_QA_PLAYWRIGHT_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "clickvibe-browser-qa", "node_modules", "playwright")
}

// RenderPreview renders an already sanitized, static HTML document (inline
// CSS, CSS data images and Chinese text included) to a real Chromium
// screenshot as PNG bytes. Page JavaScript is disabled, service workers are
// blocked, and every network request, loopback included, is refused. The
// document reaches the renderer over stdin and is never written to disk.
func RenderPreview(ctx context.Context, html []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errRenderCancelled
		}
		return nil, errRenderTimeout
	}
	run, err := os.MkdirTemp("", "clickvibe-preview-")
	if err != nil {
		return nil, errRendererFailed
	}
	defer os.RemoveAll(run)
	ctx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()
	payload, err := json.Marshal(previewPayload{
		Version: playwrightVersion, Width: previewWidth, MaxHeight: previewMaxHeight, HTML: string(html),
	})
	if err != nil {
		return nil, errRendererFailed
	}
	cmd := exec.Command("node", "-e", previewSource)
	cmd.Dir = run
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = append(playwrightEnvironment(run), "BROWSER_QA_PLAYWRIGHT_DIR="+resolvePlaywrightDir())
	stdout := clippedBuffer{limit: 8 << 10}
	p, err := startLocal(cmd, &stdout)
	if err != nil {
		return nil, errNodeMissing
	}

	select {
	case <-ctx.Done():
		p.stop(4 * time.Second)
	case <-p.done:
		p.stop(time.Second)
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, errRenderCancelled
		}
		return nil, errRenderTimeout
	}

	mapped := rendererCode(strings.TrimSpace(stdout.String()))
	if mapped != nil {
		return nil, mapped
	}
	if p.err != nil {
		return nil, errRendererFailed
	}
	data, err := readScreenshot(filepath.Join(run, "preview.png"))
	if err != nil {
		return nil, err
	}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errScreenshotFailed
	}
	if config.Width != previewWidth || config.Height < 1 || config.Height > previewMaxHeight {
		return nil, errScreenshotFailed
	}
	return data, nil
}

// readScreenshot reads the renderer's PNG through a limit of pngLimit+1
// bytes, so an oversized file is detected without reading it whole.
func readScreenshot(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errScreenshotFailed
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, pngLimit+1))
	if err != nil {
		return nil, errScreenshotFailed
	}
	if len(data) > pngLimit {
		return nil, errPNGTooLarge
	}
	if !bytes.HasPrefix(data, pngSignature) {
		return nil, errScreenshotFailed
	}
	return data, nil
}
