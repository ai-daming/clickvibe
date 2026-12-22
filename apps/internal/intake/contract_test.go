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
		"默认没有真机验收环境",
		"PR 交付门禁只要求当前 Runner、已授权环境或 CI 可自证的客观证据",
		"部署后核验",
		"不作为阻塞 PR 提交与合入的前提",
		"审查结论与交付说明须诚实列明未实测项、部署后核验清单和残余风险",
		"用户明确要求合入前真机实测且已提供可用环境",
		"本环境可补齐的验证缺口",
	} {
		if !strings.Contains(issueContract, want) {
			t.Fatalf("contract missing default acceptance environment rule %q", want)
		}
	}
}
