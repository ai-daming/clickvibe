package intake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The embedded contract is a copy of the repo contract. Run
// scripts/sync-embedded-protocols.sh from the repo root after editing
// docs/issue-contract.md.
func TestEmbeddedContractMatchesDocs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "issue-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != issueContract {
		t.Fatal("apps/internal/intake/issue-contract.md is stale; run scripts/sync-embedded-protocols.sh")
	}
	// The prompt injects this contract for drafting; its dependency example
	// must be the standalone line the server parses.
	if !strings.Contains(issueContract, "Depends-on: #") {
		t.Fatal("contract must document the standalone Depends-on dependency line")
	}
	if strings.Contains(issueContract, "Blocked by") {
		t.Fatal("contract must not advertise the unparsed legacy format")
	}
	for _, want := range []string{
		"no physical acceptance environment by default",
		"PR delivery gates only require objective evidence that the current Runner, an authorized environment, or CI can establish by itself",
		"post-deployment verification",
		"is not a prerequisite blocking PR submission and merge",
		"must honestly list untested items, the post-deployment verification checklist, and residual risks",
		"explicitly requires on-device testing before merge and has provided a usable environment",
		"gaps that this environment can close",
	} {
		if !strings.Contains(issueContract, want) {
			t.Fatalf("contract missing default acceptance environment rule %q", want)
		}
	}
}
