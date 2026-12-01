package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Question is a structured HITL question emitted by the orchestrator when a
// key business decision cannot be inferred from the codebase.
type Question struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
}

// Subtask is one unit of work inside a wave; bounded to <=2 files / <=400
// changed lines (validated against the parent base via git diff --numstat).
type Subtask struct {
	ID        string   `json:"id"`
	Summary   string   `json:"summary"`
	Files     []string `json:"files"`
	DependsOn []string `json:"depends_on,omitempty"`
}

// Plan is the strict orchestrator output contract.
type Plan struct {
	NeedsInput     *Question `json:"needs_input,omitempty"`
	CompletedWaves int       `json:"completed_waves,omitempty"`
	WaveBaseSHA    string    `json:"wave_base_sha,omitempty"`
	Waves          []Subtask `json:"waves"`
}

func parsePlan(raw string) (*Plan, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var plan Plan
	if err := dec.Decode(&plan); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	plan.CompletedWaves = 0
	plan.WaveBaseSHA = ""
	if plan.NeedsInput != nil {
		if strings.TrimSpace(plan.NeedsInput.Question) == "" {
			return nil, fmt.Errorf("empty business clarification")
		}
	} else {
		if err := plan.validate(); err != nil {
			return nil, err
		}
	}
	return &plan, nil
}

func loadPlan(raw string) (*Plan, error) {
	if raw == "" {
		return nil, fmt.Errorf("missing plan")
	}
	var plan Plan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return nil, fmt.Errorf("decode stored plan: %w", err)
	}
	return &plan, nil
}

// validate enforces the wave/subtask invariants: unique ids, resolvable
// dependencies, acyclic graph, and per-subtask file bound.
func (p *Plan) validate() error {
	if len(p.Waves) == 0 {
		return fmt.Errorf("plan has no waves")
	}
	seen := map[string]bool{}
	for i, w := range p.Waves {
		if w.ID == "" {
			return fmt.Errorf("wave %d: empty id", i)
		}
		if seen[w.ID] {
			return fmt.Errorf("duplicate subtask id %q", w.ID)
		}
		seen[w.ID] = true
		if len(w.Files) > maxSubtaskFiles {
			return fmt.Errorf("subtask %s touches %d files (max %d)", w.ID, len(w.Files), maxSubtaskFiles)
		}
		if len(w.Files) == 0 {
			return fmt.Errorf("subtask %s declares no files", w.ID)
		}
	}
	for _, w := range p.Waves {
		for _, dep := range w.DependsOn {
			if !seen[dep] {
				return fmt.Errorf("subtask %s depends on unknown %q", w.ID, dep)
			}
		}
	}
	if _, err := orderWaves(p.Waves); err != nil {
		return err
	}
	return nil
}

// orderWaves returns deterministic topologically ordered waves. Subtasks with
// no mutual dependency are grouped into the same wave; ties are broken by id
// so the merged result of disjoint patches is deterministic.
func orderWaves(subs []Subtask) ([][]Subtask, error) {
	byID := make(map[string]Subtask, len(subs))
	for _, s := range subs {
		byID[s.ID] = s
	}
	remaining := make(map[string]bool, len(subs))
	for _, s := range subs {
		remaining[s.ID] = true
	}
	done := map[string]bool{}
	var waves [][]Subtask

	for len(remaining) > 0 {
		var ready []string
		for id := range remaining {
			ok := true
			for _, dep := range byID[id].DependsOn {
				if !done[dep] {
					ok = false
					break
				}
			}
			if ok {
				ready = append(ready, id)
			}
		}
		if len(ready) == 0 {
			return nil, fmt.Errorf("dependency cycle in plan")
		}
		sort.Strings(ready)
		wave := make([]Subtask, 0, len(ready))
		for _, id := range ready {
			wave = append(wave, byID[id])
			delete(remaining, id)
			done[id] = true
		}
		waves = append(waves, wave)
	}
	return waves, nil
}
