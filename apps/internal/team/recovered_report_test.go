package team

import (
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"strings"
	"testing"
)

func TestRecoveredReportCanBeReadFromHistory(t *testing.T) {
	r := p.Review{Round: 6, Decision: "approve", Object: "acceptance/report.md", ObjectDigest: strings.Repeat("1a", 32)}
	history := (&team{}).reviewHistory([]p.Review{r}, nil)
	if !strings.Contains(history, r.Object) || !strings.Contains(history, r.ObjectDigest) {
		t.Fatalf("missing archive lookup key: %s", history)
	}
}
