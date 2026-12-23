package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	teamDiagnosticPending  = "diagnostic-pending.json"
	teamDiagnosticSent     = "diagnostic-sent"
	runnerDiagnosticPrefix = "runner-fault-"
	runnerFaultSpoolLimit  = 100
)

func (c *Client) diagnostic(phase, detail string) p.ExecutionDiagnostic {
	detail = p.ExecutionDiagnosticText(detail, c.dir, c.key, c.token)
	return p.ExecutionDiagnostic{ID: fmt.Sprintf("%x", sha256.Sum256([]byte(phase+"\x00"+detail+"\x00"+time.Now().UTC().Format(time.RFC3339Nano)))), Phase: phase, Detail: detail}
}

func (c *Client) sendTeamDiagnostic(ctx context.Context) error {
	if _, err := os.Lstat(filepath.Join(c.dir, teamDiagnosticSent)); err == nil {
		return nil
	}
	path := filepath.Join(c.dir, teamDiagnosticPending)
	var d p.ExecutionDiagnostic
	if err := load(path, &d); errors.Is(err, os.ErrNotExist) {
		f, st, err := openLocalArtifact(filepath.Join(c.dir, teamLogName))
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err = f.Seek(max(0, st.Size()-p.MaxDiagnosticBytes), io.SeekStart); err != nil {
			return err
		}
		tail, err := io.ReadAll(io.LimitReader(f, p.MaxDiagnosticBytes))
		if err != nil {
			return err
		}
		text := string(tail)
		if st.Size() > p.MaxDiagnosticBytes {
			_, text, _ = strings.Cut(text, "\n")
		}
		d = c.diagnostic("team exit", teamDiagnosticSummary(text))
		if d.Detail == "" {
			return nil
		}
		if err := store(path, d); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	d.Detail = p.ExecutionDiagnosticText(d.Detail, c.dir, c.key, c.token)
	if err := c.send(ctx, "diagnostic", d, nil, false); err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(c.dir, teamDiagnosticSent))
}

// Only lifecycle and diagnostic fields from the logger cross this boundary.
func teamDiagnosticSummary(tail string) string {
	lines := strings.Split(strings.TrimSpace(tail), "\n")
	var summary []string
	finished := false
	for i := len(lines) - 1; i >= 0 && len(summary) < 4; i-- {
		var rec struct {
			Message string `json:"msg"`
			Status  string `json:"status"`
			Err     string `json:"err"`
		}
		if json.Unmarshal([]byte(lines[i]), &rec) != nil || rec.Message == "" {
			continue
		}
		finished = finished || rec.Message == "team finished"
		summary = append(summary, strings.TrimSpace(rec.Message+" "+rec.Status+" "+rec.Err))
	}
	if !finished {
		summary = append([]string{"team exited before recording its terminal status"}, summary...)
	}
	// Most recent record comes last so the bounded tail keeps it.
	slices.Reverse(summary)
	return strings.Join(summary, " | ")
}

type runnerFaults struct {
	client *Client
	mu     sync.Mutex
	last   map[string]string
}

func (f *runnerFaults) note(phase string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.last, phase)
		return
	}
	detail := err.Error()
	var response *serverFailure
	if errors.As(err, &response) {
		detail = response.LogValue().String()
	}
	d := f.client.diagnostic(phase, detail)
	if d.Detail == "" || f.last[phase] == d.Detail {
		return
	}
	paths, _ := filepath.Glob(filepath.Join(f.client.dir, runnerDiagnosticPrefix+"*.json"))
	for _, path := range paths[:max(0, len(paths)+1-runnerFaultSpoolLimit)] {
		_ = os.Remove(path)
	}
	name := fmt.Sprintf("%s%020d-%s.json", runnerDiagnosticPrefix, time.Now().UnixNano(), d.ID)
	if err := store(filepath.Join(f.client.dir, name), d); err == nil {
		f.last[phase] = d.Detail
	}
}

func (f *runnerFaults) drain(ctx context.Context) {
	files, err := os.ReadDir(f.client.dir)
	if err != nil {
		return
	}
	for _, ent := range files {
		if !strings.HasPrefix(ent.Name(), runnerDiagnosticPrefix) || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(f.client.dir, ent.Name())
		var d p.ExecutionDiagnostic
		if err = load(path, &d); err != nil {
			continue
		}
		d.Detail = p.ExecutionDiagnosticText(d.Detail, f.client.dir, f.client.token)
		if err = f.client.send(ctx, "diagnostic", d, nil, false); err != nil {
			return
		}
		_ = os.Remove(path)
	}
}
