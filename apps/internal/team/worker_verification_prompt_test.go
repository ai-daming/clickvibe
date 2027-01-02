package team

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestWorkerVerificationPrompt keeps the Worker's mandatory role-level
// verification guidance in instructions(): it applies to every Worker,
// including one with a bound custom professional definition. Assertions use
// short, stable concept fragments instead of whole sentences.
func TestWorkerVerificationPrompt(t *testing.T) {
	fragments := []string{
		"smallest scope",
		"explicit authorization",
		"formal check",
		"original exit status",
		"complete output",
		"grep, head",
		"unrelated baseline",
		"remains unverified",
		"new evidence",
	}
	text := memberInstructions(&team{}, &member{id: "w", role: "worker"})
	for _, want := range fragments {
		if !strings.Contains(text, want) {
			t.Errorf("worker prompt missing %q", want)
		}
	}

	custom := p.Models{Specialists: []p.Specialist{{ID: "css", Name: "CSSer", Prompt: "Style with your own checklist."}}, Bindings: map[string]string{"worker": "css"}}
	binds, err := bindRoles(custom, newSkillCache())
	if err != nil {
		t.Fatal(err)
	}
	ctext := memberInstructions(&team{}, &member{id: "w", role: "worker", prof: binds["worker"].prof})
	for _, want := range fragments {
		if !strings.Contains(ctext, want) {
			t.Errorf("custom worker prompt missing %q", want)
		}
	}
}
