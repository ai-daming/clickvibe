package intakeagent

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
)

const piSessionHeaderLimit = 16 << 10

// nativeLeadRef describes the session owned by the local adapter for the
// current Lead turn. It is nil outside Lead or until the adapter has
// collected its own session identity.
func nativeLeadRef(ctx context.Context, backend string) *leadsession.Ref {
	l := leadFrom(ctx)
	if l == nil {
		return nil
	}
	l.mu.Lock()
	nativeID, sha := l.nativeID, l.sha
	l.mu.Unlock()
	if nativeID == "" {
		return nil
	}
	model := ""
	if l.p != nil {
		model = l.p.model
	}
	return &leadsession.Ref{
		Key:     filepath.Base(filepath.Dir(l.snap)),
		ID:      nativeID,
		BaseSHA: sha,
		Repo:    l.req.Repo,
		Branch:  l.req.BaseBranch,
		Backend: backend,
		Model:   model,
	}
}

// piSessionID reads only the bounded first line of a pi.jsonl transcript.
// A missing or malformed header yields no identity; later lines are never
// consulted.
func piSessionID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024), piSessionHeaderLimit+1)
	if !scanner.Scan() {
		return ""
	}
	var header struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if json.Unmarshal(scanner.Bytes(), &header) != nil {
		return ""
	}
	if header.Type != "session" || !validPiSessionID(header.ID) {
		return ""
	}
	return header.ID
}

func validPiSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}
