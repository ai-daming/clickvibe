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
}
