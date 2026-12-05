package browserqa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func runScenario(ctx context.Context, d driver, spec scenario, cwd, run string) (browserResult, error) {
	call := invocation{URL: spec.URL, Steps: spec.Steps, Run: run}
	if spec.Service == nil {
		return d.run(ctx, call)
	}
	serviceDir, err := os.MkdirTemp(run, "service-")
	if err != nil {
		return browserResult{}, fmt.Errorf("make Browser QA service directory: %w", err)
	}
	defer os.RemoveAll(serviceDir)
	portFile := filepath.Join(serviceDir, "port")
	cmd := exec.Command(spec.Service.Command[0], spec.Service.Command[1:]...)
	cmd.Dir = cwd
	cmd.Env = serviceEnvironment(portFile)
	if err := ctx.Err(); err != nil {
		return browserResult{}, err
	}
	app, err := startLocal(cmd, io.Discard)
	if err != nil {
		return browserResult{}, commandError("start Browser QA service", err, "")
	}
	defer app.stop(time.Second)
	stopOnCancel := context.AfterFunc(ctx, func() { app.stop(time.Second) })
	defer stopOnCancel()

	origin, err := waitReady(ctx, app, portFile, spec.Service.Ready)
	if err != nil {
		app.stop(time.Second)
		detail := diagnostic(app.stderr.String())
		if detail != "" {
			return browserResult{}, fmt.Errorf("Browser QA service readiness: %w; stderr: %s", err, detail)
		}
		return browserResult{}, fmt.Errorf("Browser QA service readiness: %w", err)
	}
	call.URL = origin + spec.Path
	browserCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-app.done:
			cancel(commandError("Browser QA service stopped", app.err, app.stderr.String()))
		case <-browserCtx.Done():
		}
	}()
	result, err := d.run(browserCtx, call)
	if ctx.Err() == nil {
		select {
		case <-app.done:
			err = commandError("Browser QA service stopped", app.err, app.stderr.String())
		default:
		}
	}
	return result, err
}

func serviceEnvironment(portFile string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "CLICKVIBE_") && !credentialKey(key) &&
			key != "HOST" && key != "PORT" && key != "BROWSER_QA_PORT_FILE" {
			env = append(env, entry)
		}
	}
	return append(env, "HOST=127.0.0.1", "PORT=0", "BROWSER_QA_PORT_FILE="+portFile)
}

func waitReady(ctx context.Context, p *localProcess, portFile, path string) (string, error) {
	// The child owns the ephemeral bind. Probing only its published port avoids
	// the listen-close-rebind race between parallel worktrees.
	client := &http.Client{
		Timeout:       400 * time.Millisecond,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	return waitReadyWithClient(ctx, p, portFile, path, client)
}

func waitReadyWithClient(ctx context.Context, p *localProcess, portFile, path string, client *http.Client) (string, error) {
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	last := "service has not published a local port"
	for {
		port, readErr := publishedPort(portFile)
		if readErr == nil {
			origin := "http://127.0.0.1:" + strconv.Itoa(port)
			resp, err := probe(ctx, client, origin+path)
			if err == nil && resp >= 200 && resp < 300 {
				select {
				case <-p.done:
					if ctx.Err() != nil {
						return "", fmt.Errorf("%w, last check: %s", ctx.Err(), last)
					}
					return "", commandError("service exited", p.err, "")
				default:
				}
				return origin, nil
			}
			if err == nil {
				last = fmt.Sprintf("health endpoint returned HTTP %d", resp)
			} else if ctxErr := ctx.Err(); ctxErr != nil {
				// Cancellation can interrupt the probe or stop the service mid-request.
				return "", fmt.Errorf("%w, last check: %s", ctxErr, last)
			} else {
				last = diagnostic(err.Error())
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			last = "read published service port: " + diagnostic(readErr.Error())
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%w, last check: %s", ctx.Err(), last)
		case <-p.done:
			if ctx.Err() != nil {
				return "", fmt.Errorf("%w, last check: %s", ctx.Err(), last)
			}
			return "", commandError("service exited", p.err, "")
		case <-ticker.C:
		}
	}
}

func publishedPort(path string) (int, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() > 12 {
		return 0, errors.New("port file must contain a local TCP port")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New("invalid service port")
	}
	return port, nil
}

func probe(ctx context.Context, client *http.Client, target string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}
