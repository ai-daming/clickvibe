package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const runnerDiagnosticLimit = 100

func (s *Server) recordExecutionDiagnostic(key, runner string, d p.ExecutionDiagnostic, secrets ...string) error {
	if !p.ArtifactDigest(d.ID) {
		return errors.New("invalid diagnostic identifier")
	}
	d.Detail = p.ExecutionDiagnosticText(d.Detail, secrets...)
	if d.Detail == "" {
		return errors.New("empty diagnostic")
	}
	if key != "" {
		// An origin survives normal Team exit and lease revocation. It can
		// attribute a historical diagnostic without granting any execution rights.
		if d.Phase != "team exit" {
			return errors.New("invalid Team diagnostic phase")
		}
		return s.archiveEvent(key, p.Event{ID: "diagnostic-" + d.ID, Kind: p.TeamDiagnosticKind,
			Agent: "runner", Role: "runner", Session: p.RunSession(key), Text: d.Detail})
	}
	if !runnerIDPattern.MatchString(runner) {
		return errors.New("invalid diagnostic Runner identity")
	}
	switch d.Phase {
	case "runner exit", "claim", "drain", "team process", "sweep", "heartbeat", "storage report":
	default:
		return errors.New("invalid Runner diagnostic phase")
	}
	s.runnerDiagnostics.Lock()
	defer s.runnerDiagnostics.Unlock()
	dir := filepath.Join(s.root, "runner-diagnostics", runner)
	if err := ensureManagedDirUnder(s.root, dir); err != nil {
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name(), "-"+d.ID+".json") {
			if data, ok := readFactFile(filepath.Join(dir, file.Name())); ok {
				var existing p.ExecutionDiagnostic
				if json.Unmarshal(data, &existing) == nil && existing.ID == d.ID {
					s.recordRunnerStorageDiagnostic(runner, existing)
				}
			}
			return nil
		}
	}
	now := s.now().UTC()
	d.Time = now.Format(time.RFC3339Nano)
	name := now.Format("20060102T150405.000000000Z") + "-" + d.ID + ".json"
	if err := s.atomicWrite(filepath.Join(dir, name), d); err != nil {
		return err
	}
	s.recordRunnerStorageDiagnostic(runner, d)
	for _, file := range files[:max(0, len(files)+1-runnerDiagnosticLimit)] {
		if err := os.Remove(filepath.Join(dir, file.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Server) serveRunnerDiagnostics(w http.ResponseWriter, r *http.Request) {
	runner := r.URL.Query().Get("runner_id")
	if !runnerIDPattern.MatchString(runner) {
		http.Error(w, "invalid Runner identity", http.StatusBadRequest)
		return
	}
	s.runnerDiagnostics.Lock()
	defer s.runnerDiagnostics.Unlock()
	var out = []p.ExecutionDiagnostic{}
	err := walkEntries(filepath.Join(s.root, "runner-diagnostics", runner), func(d p.ExecutionDiagnostic) { out = append(out, d) })
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, "Runner diagnostics unavailable", http.StatusInternalServerError)
		return
	}
	slices.Reverse(out)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
