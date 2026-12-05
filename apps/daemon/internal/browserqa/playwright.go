package browserqa

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed playwright.cjs
var playwrightSource string

const playwrightVersion = "1.61.1"

type playwright struct{}

func (playwright) run(ctx context.Context, call invocation) (browserResult, error) {
	if err := ctx.Err(); err != nil {
		return browserResult{}, context.Cause(ctx)
	}
	data, err := json.Marshal(struct {
		URL     string `json:"url"`
		Steps   []step `json:"steps"`
		Version string `json:"version"`
	}{call.URL, call.Steps, playwrightVersion})
	if err != nil {
		return browserResult{}, fmt.Errorf("encode Playwright invocation: %w", err)
	}
	defer os.RemoveAll(filepath.Join(call.Run, "profile"))
	cmd := exec.Command("node", "-e", playwrightSource)
	cmd.Dir = call.Run
	cmd.Stdin = bytes.NewReader(data)
	cmd.Env = playwrightEnvironment(call.Run)
	stdout := clippedBuffer{limit: 128 << 10}
	p, err := startLocal(cmd, &stdout)
	if err != nil {
		return browserResult{}, commandError("start Playwright (Node.js is required)", err, "")
	}

	select {
	case <-ctx.Done():
		p.stop(4 * time.Second)
		err = fmt.Errorf("Playwright: %w", context.Cause(ctx))
	case <-p.done:
		if p.err != nil {
			err = commandError("run Playwright", p.err, p.stderr.String())
		}
		p.stop(time.Second)
	}

	if ctx.Err() != nil {
		err = fmt.Errorf("Playwright: %w", context.Cause(ctx))
	}

	// Best-effort on cancellation, when Chromium may not have returned all
	// events. The caller still writes the cancellation and any screenshot.
	var result browserResult
	if decodeErr := json.Unmarshal([]byte(stdout.String()), &result); decodeErr != nil && err == nil {
		err = commandError("read Playwright results", decodeErr, p.stderr.String())
	}
	return result, err
}

func playwrightEnvironment(run string) []string {
	env := []string{"TMPDIR=" + run}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "PATH", "HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "LANG", "LC_ALL",
			"PLAYWRIGHT_BROWSERS_PATH", "BROWSER_QA_PLAYWRIGHT_DIR":
			env = append(env, entry)
		}
	}
	return env
}
