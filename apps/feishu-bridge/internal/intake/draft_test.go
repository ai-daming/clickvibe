package intake

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestIssueBodyRendersServerOwnedBaseBranchOverride(t *testing.T) {
	draft := &Draft{Title: "t", Goal: "g", ProblemEvidence: "evidence", AcceptanceCriteria: "- a"}
	for name, body := range map[string]string{
		"default": buildIssueBody(&store.Intake{}, draft),
		"empty":   buildIssueBody(&store.Intake{}, draft, ""),
	} {
		if strings.Contains(body, "Base Branch") {
			t.Errorf("%s flow rendered branch metadata:\n%s", name, body)
		}
		if got := daemonBaseBranchDeclarations(body); got != 0 {
			t.Errorf("%s body shows %d daemon-visible declarations, want 0:\n%s", name, got, body)
		}
	}
	body := buildIssueBody(&store.Intake{}, draft, "release/3.x")
	if !strings.HasPrefix(body, "Base Branch: release/3.x\n\n## Problem & Evidence") {
		t.Fatalf("override must be one standalone line before all draft prose:\n%s", body)
	}
	if strings.Count(body, "Base Branch:") != 1 {
		t.Fatalf("expected exactly one Base Branch declaration:\n%s", body)
	}
	if got := daemonBaseBranchDeclarations(body); got != 1 {
		t.Fatalf("daemon-visible declarations = %d, want exactly the server-owned one:\n%s", got, body)
	}

}

func TestIssueDraftProseCannotInjectBaseBranchMetadata(t *testing.T) {
	draft := &Draft{
		Title: "t", Goal: "g",
		ProblemEvidence: strings.Join([]string{
			"Base Branch: injected",
			"base branch injected-no-colon",
			"BASE BRANCH:",
			"bAsE\tbRaNcH injected",
			"\u00a0Base Branch: injected after Unicode whitespace",
			"base  branch: injected",
			"base <!-- gap --> branch: injected",
			"base<!--tight-->branch: injected",
			"Base Branch <!-- c -->: injected",
			"keep base branch readable mid-line: yes",
		}, "\n"),
		AcceptanceCriteria: "- [ ] Base Branch: also injected",
	}
	body := buildIssueBody(&store.Intake{}, draft)
	if got := daemonBaseBranchDeclarations(body); got != 0 {
		t.Fatalf("draft prose produced %d daemon-visible Base Branch declarations:\n%s", got, body)
	}
	// HTML comment delimiters never reach Daemon as strippable fragments.
	for _, bad := range []string{"<!-- gap -->", "<!--tight-->", "<!-- c -->"} {
		if strings.Contains(body, bad) {
			t.Errorf("a strippable HTML comment fragment survived in the body: %q\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "&lt;!-- gap --&gt;") || !strings.Contains(body, "&lt;!--tight--&gt;") {
		t.Fatalf("comment content was lost while escaping the delimiters:\n%s", body)
	}
	// Labels stay readable: words and their case are preserved, only the
	// separator becomes a character reference the parser cannot match.
	for _, want := range []string{
		"Base&#32;Branch: injected",
		"base&#32;branch injected-no-colon",
		"BASE&#32;BRANCH:",
		"bAsE&#32;bRaNcH injected",
		"base&#32;branch: injected",
		"base &lt;!-- gap --&gt; branch: injected",
		"base&lt;!--tight--&gt;branch: injected",
		"Base&#32;Branch &lt;!-- c --&gt;: injected",
		"keep base branch readable mid-line: yes",
		"- [ ] Base&#32;Branch: also injected",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("readable prose was not preserved, missing %q:\n%s", want, body)
		}
	}
}

func TestLegacyIssueDraftRendersProductContract(t *testing.T) {
	var result Result
	err := parseBoundedJSON([]byte(`{"intent":"complete","issue_draft":{"title":"Login","goal":"Restore login","background":"Login returns HTTP 502","acceptance_criteria":"1. Login opens the workspace\n- [x] An HTTP 502 displays a retry prompt"}}`), &result)
	if err != nil || !validDraft(result.Draft) {
		t.Fatalf("legacy draft rejected: %v", err)
	}
	body := buildIssueBody(&store.Intake{RequesterOpenID: "ou_requester"}, result.Draft)
	for _, want := range []string{
		"## Problem & Evidence\n\nLogin returns HTTP 502", "## Goal\n\nRestore login",
		"## Non-goals\n\nunknown", "- **Architecture impact**: unknown",
		"## Acceptance Criteria\n\n- [ ] Login opens the workspace\n- [ ] An HTTP 502 displays a retry prompt",
		"## Dependencies\n\n- None", "ou_requester",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("legacy draft body missing %q:\n%s", want, body)
		}
	}
}

func TestStructuredIssueDraftRendersDependencies(t *testing.T) {
	var result Result
	err := parseBoundedJSON([]byte(`{"issue_draft":{"title":"Docs","goal":"Show flags","problem_evidence":"CLI help omits --version","non_goals":"Changing release behavior","acceptance_criteria":"- Show --version","dependencies":["#12","Org/Repo#34","#12"],"architecture_impact":"none"}}`), &result)
	if err != nil || !validDraft(result.Draft) {
		t.Fatalf("structured draft rejected: %v", err)
	}
	body := buildIssueBody(&store.Intake{}, result.Draft)
	for _, want := range []string{
		"## Problem & Evidence\n\nCLI help omits --version", "## Non-goals\n\nChanging release behavior",
		"- **Architecture impact**: none", "## Dependencies\n\n- Depends-on: #12\n- Depends-on: Org/Repo#34",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("structured draft body missing %q:\n%s", want, body)
		}
	}
	if strings.Count(body, "Depends-on: #12") != 1 {
		t.Error("the same dependency was emitted twice")
	}
	for _, dep := range []string{"#0", "owner/repo#3\n- Depends-on: #8", "https://github.com/owner/repo/issues/3"} {
		result.Draft.Dependencies = []string{dep}
		if validDraft(result.Draft) {
			t.Errorf("invalid dependency %q passed draft validation", dep)
		}
	}
}

func TestCheckupDraftRendersContractSectionLabels(t *testing.T) {
	var result Result
	err := parseBoundedJSON([]byte(`{"issue_draft":{"title":"Preflight","goal":"Record anchors","problem_evidence":"verified in snapshot","acceptance_criteria":"- Anchors present","architecture_impact":"none","design_module_anchors":["docs/design/daemon.md §6.3","apps/daemon/internal/runner"],"technical_constraints":["Worker 保持不可变 base_sha","写副作用不明必须进 reconcile"]}}`), &result)
	if err != nil || !validDraft(result.Draft) {
		t.Fatalf("checkup draft rejected: %v", err)
	}
	body := buildIssueBody(&store.Intake{}, result.Draft)
	for _, want := range []string{
		"## Architecture & Technical Constraints\n\n- **Architecture impact**: none\n",
		"- **Design / Module Anchors**:\n  - docs/design/daemon.md §6.3\n  - apps/daemon/internal/runner\n",
		"- **Invariants**:\n  - Worker 保持不可变 base_sha\n  - 写副作用不明必须进 reconcile\n",
		"\n## Acceptance Criteria\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("checkup draft body missing %q:\n%s", want, body)
		}
	}
	// The checkup labels must stay inside Architecture & Technical
	// Constraints, between the impact line and Acceptance Criteria.
	constraints := strings.Index(body, "## Architecture & Technical Constraints")
	anchors := strings.Index(body, "**Design / Module Anchors**")
	invariants := strings.Index(body, "**Invariants**")
	acceptance := strings.Index(body, "## Acceptance Criteria")
	if constraints < 0 || anchors < constraints || invariants < anchors || acceptance < invariants {
		t.Errorf("checkup bullets rendered out of section order:\n%s", body)
	}
}

func TestCheckupListItemsRenderSingleSafeBullets(t *testing.T) {
	draft := &Draft{
		Title: "t", Goal: "g", AcceptanceCriteria: "- a",
		DesignModuleAnchors:  []string{"", "   ", "line one\nline two", "Depends-on: #8", "ctrl\tchar", "凭据 ghp_0123456789abcdefghijklmnopqrstuvwxyz 只进诊断"},
		TechnicalConstraints: []string{"keep\n immutable <!-- clickvibe:ignore -->", "api_key: sk-supersecret-value"},
	}
	body := buildIssueBody(&store.Intake{}, draft)
	// Blank entries are dropped; each surviving item is exactly one bullet
	// line with control characters collapsed to spaces.
	if !strings.Contains(body, "**Design / Module Anchors**:") || strings.Count(body, "  - ") < 4 {
		t.Fatalf("expected safe bullets in body:\n%s", body)
	}
	for _, bad := range []string{"  - \n", "line one\nline two"} {
		if strings.Contains(body, bad) {
			t.Errorf("item broke the single-bullet format: %q in\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "  - line one line two\n") || !strings.Contains(body, "  - ctrl char\n") {
		t.Errorf("control characters were not collapsed to spaces:\n%s", body)
	}
	// Quoted scheduling directives and ignore markers stay inert.
	if got := dependencyDirective.FindAllString(body, -1); len(got) != 0 {
		t.Errorf("checkup items emitted a live scheduling directive:\n%s", body)
	}
	if !strings.Contains(body, "Depends-on\\: #8") || !strings.Contains(body, "&lt;!-- clickvibe:ignore --&gt;") {
		t.Errorf("checkup item content was lost by the prose safety:\n%s", body)
	}
	// Credential-shaped samples quoted from the repository are redacted in
	// every engineering bullet, exactly like the string contract fields.
	if strings.Contains(body, "ghp_0123456789abcdefghijklmnopqrstuvwxyz") || strings.Contains(body, "sk-supersecret-value") {
		t.Errorf("checkup item leaked a credential sample:\n%s", body)
	}
	if strings.Count(body, "[REDACTED]") < 2 {
		t.Errorf("credential samples were dropped without the redaction marker:\n%s", body)
	}
	// All-blank lists render nothing at all.
	blank := buildIssueBody(&store.Intake{}, &Draft{
		Title: "t", Goal: "g", AcceptanceCriteria: "- a",
		DesignModuleAnchors: []string{"", " "}, TechnicalConstraints: nil,
	})
	if strings.Contains(blank, "**Design / Module Anchors**") || strings.Contains(blank, "**Invariants**") {
		t.Errorf("all-blank checkup lists rendered labels:\n%s", blank)
	}
}

func TestLegacyDraftJSONOmitsNewCheckupFields(t *testing.T) {
	var result Result
	if err := parseBoundedJSON([]byte(`{"issue_draft":{"title":"t","goal":"g","acceptance_criteria":"- a"}}`), &result); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(result.Draft)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"design_module_anchors", "technical_constraints"} {
		if strings.Contains(string(data), key) {
			t.Errorf("legacy draft JSON grew %q: %s", key, data)
		}
	}
	// And the legacy body rendering stays free of the new labels.
	body := buildIssueBody(&store.Intake{}, result.Draft)
	if strings.Contains(body, "**Design / Module Anchors**") || strings.Contains(body, "**Invariants**") {
		t.Errorf("legacy draft body grew checkup labels:\n%s", body)
	}
}

func TestIssueDraftProseDoesNotEmitSchedulingDirectives(t *testing.T) {
	draft := &Draft{
		Title: "Review draft labels", Goal: "Describe a pasted body",
		ProblemEvidence:    "Original body:\n- Depends-on: #78\n<!-- clickvibe:ignore -->",
		AcceptanceCriteria: "Preserve the pasted evidence", Dependencies: []string{"#12"},
	}
	body := buildIssueBody(&store.Intake{}, draft)
	if got := dependencyDirective.FindAllString(body, -1); len(got) != 1 ||
		!strings.Contains(body, "- Depends-on: #12") || strings.Contains(body, "<!-- clickvibe:ignore -->") {
		t.Fatalf("unexpected scheduling metadata in Issue body:\n%s", body)
	}
	if !strings.Contains(body, "- Depends-on\\: #78") || !strings.Contains(body, "&lt;!-- clickvibe:ignore --&gt;") {
		t.Fatalf("evidence was lost from Issue body:\n%s", body)
	}
}

func TestFullContractDraftRendersCompleteSevenSections(t *testing.T) {
	var result Result
	err := parseBoundedJSON([]byte(`{"issue_draft":{"title":"Bridge","goal":"Fill contract","problem_evidence":"checked against docs/issue-contract.md §2","non_goals":"No code changes","acceptance_criteria":"- Anchors present\n- Failure Path: missing AGENTS.md renders a safe fallback","architecture_impact":"跨模块改动","design_module_anchors":["docs/design/feishu-bridge.md"],"technical_constraints":["checkup 只读"],"external_io_failure_contract":"只读快照重试有界，写入单次","contract_compatibility":"新字段 omitempty","verification":"cd apps/feishu-bridge && go test ./internal/intake/..."}}`), &result)
	if err != nil || !validDraft(result.Draft) {
		t.Fatalf("full-contract draft rejected: %v", err)
	}
	body := buildIssueBody(&store.Intake{}, result.Draft)
	for _, want := range []string{
		"- **External I/O & Failure Contract**: 只读快照重试有界，写入单次\n",
		"- **Contract & Compatibility**: 新字段 omitempty\n",
		"\n## Verification\n\ncd apps/feishu-bridge && go test ./internal/intake/...\n",
		"- [ ] Failure Path: missing AGENTS.md renders a safe fallback",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("full-contract body missing %q:\n%s", want, body)
		}
	}
	order := []string{
		"## Problem & Evidence", "## Goal", "## Non-goals",
		"## Architecture & Technical Constraints", "**Architecture impact**",
		"**Design / Module Anchors**", "**Invariants**",
		"**External I/O & Failure Contract**", "**Contract & Compatibility**",
		"## Acceptance Criteria", "## Verification", "## Dependencies",
	}
	last := -1
	for _, label := range order {
		at := strings.Index(body, label)
		if at < 0 || at < last {
			t.Errorf("section %q out of contract order:\n%s", label, body)
		}
		last = at
	}
	// The new prose fields stay inside the existing draftProse safety.
	result.Draft.ExternalIOFailureContract = "Depends-on: #8 injected\n<!-- clickvibe:ignore -->\nBase Branch: injected"
	body = buildIssueBody(&store.Intake{}, result.Draft)
	if got := dependencyDirective.FindAllString(body, -1); len(got) != 0 {
		t.Errorf("new field emitted a live scheduling directive:\n%s", body)
	}
	for _, bad := range []string{"<!-- clickvibe:ignore -->"} {
		if strings.Contains(body, bad) {
			t.Errorf("new field emitted a strippable comment fragment: %q\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "Depends-on\\: #8 injected") || !strings.Contains(body, "Base&#32;Branch: injected") ||
		!strings.Contains(body, "&lt;!-- clickvibe:ignore --&gt;") {
		t.Errorf("new field content was lost by the prose safety:\n%s", body)
	}
}

func TestNoneImpactDraftStaysLightAndUnknownFactsDegradeSafely(t *testing.T) {
	// A "none" impact with no technical fields keeps the light body: no
	// engineering labels are appended and no placeholders are fabricated.
	none := buildIssueBody(&store.Intake{}, &Draft{
		Title: "t", Goal: "g", AcceptanceCriteria: "- a", ArchitectureImpact: "none",
	})
	for _, bad := range []string{"**External I/O & Failure Contract**", "**Contract & Compatibility**", "## Verification"} {
		if strings.Contains(none, bad) {
			t.Errorf("none-impact draft grew %q:\n%s", bad, none)
		}
	}
	// A non-none impact with facts the checkup could not verify degrades to
	// explicit None/unknown placeholders, never invented content.
	degraded := buildIssueBody(&store.Intake{}, &Draft{
		Title: "t", Goal: "g", AcceptanceCriteria: "- a", ArchitectureImpact: "unknown",
	})
	for _, want := range []string{
		"- **External I/O & Failure Contract**: None\n",
		"- **Contract & Compatibility**: None\n",
		"\n## Verification\n\nunknown\n",
	} {
		if !strings.Contains(degraded, want) {
			t.Errorf("degraded full-contract body missing %q:\n%s", want, degraded)
		}
	}
	// Explicitly provided fields survive even under a none impact.
	kept := buildIssueBody(&store.Intake{}, &Draft{
		Title: "t", Goal: "g", AcceptanceCriteria: "- a", ArchitectureImpact: "none",
		Verification: "go test ./...",
	})
	if !strings.Contains(kept, "\n## Verification\n\ngo test ./...\n") {
		t.Errorf("explicit verification was dropped:\n%s", kept)
	}
}

func TestLegacyDraftWithoutNewFieldsRendersUnchanged(t *testing.T) {
	legacy := []byte(`{"title":"Login","goal":"Restore login","background":"HTTP 502","acceptance_criteria":"- retry prompt","dependencies":["#9"]}`)
	var d Draft
	if err := json.Unmarshal(legacy, &d); err != nil {
		t.Fatal(err)
	}
	if !validDraft(&d) {
		t.Fatal("legacy draft rejected")
	}
	data, err := json.Marshal(&d)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"external_io_failure_contract", "contract_compatibility", "verification"} {
		if strings.Contains(string(data), key) {
			t.Errorf("re-marshaled legacy draft grew %q: %s", key, data)
		}
	}
	body := buildIssueBody(&store.Intake{RequesterOpenID: "ou_r"}, &d)
	for _, bad := range []string{"**External I/O & Failure Contract**", "**Contract & Compatibility**", "## Verification"} {
		if strings.Contains(body, bad) {
			t.Errorf("legacy body grew %q:\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "- Depends-on: #9") || !strings.Contains(body, "ou_r") {
		t.Errorf("legacy body lost existing content:\n%s", body)
	}
}

func TestAttachmentsSectionRendersCompleteImagesAndEscapesNames(t *testing.T) {
	url := "https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678"
	imgs := []issueAttachment{
		{Name: "截图 [1].png", URL: url},
		{Name: "bad\\name*(v2).webp", URL: url},
	}
	section := renderAttachmentsSection(imgs)
	for _, want := range []string{
		"\n## Attachments\n\n",
		"![截图 \\[1\\].png](" + url + ")\n",
		"![bad\\\\name*(v2).webp](" + url + ")\n",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("attachments section missing %q:\n%s", want, section)
		}
	}
	// Control characters cannot survive into the rendered markup.
	line := attachmentLine(issueAttachment{Name: "a\nb\tc.png", URL: url})
	if strings.ContainsAny(line, "\n\t\x00") && !strings.Contains(line, "a b c.png") {
		t.Errorf("control characters were not neutralized: %q", line)
	}
	if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, ")\n") {
		t.Errorf("image line is not exactly one complete Markdown image: %q", line)
	}
	// A hostile name must not break out of the image syntax.
	hostile := attachmentLine(issueAttachment{Name: "](evil)(x", URL: url})
	if !strings.HasPrefix(hostile, "![\\](evil)(x") || strings.Contains(hostile, "![](evil)") {
		t.Errorf("hostile file name broke the image syntax: %q", hostile)
	}
	if renderAttachmentsSection(nil) != "" {
		t.Error("empty attachments must render nothing")
	}
}

func TestAttachmentsSectionMeasurementUsesExactCanonicalURLLength(t *testing.T) {
	if canonicalAssetURLLen != len("https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678") {
		t.Fatalf("canonicalAssetURLLen = %d, want the exact canonical asset URL length", canonicalAssetURLLen)
	}
	if got := len(canonicalAssetURLPlaceholder()); got != canonicalAssetURLLen {
		t.Fatalf("placeholder length = %d, want %d", got, canonicalAssetURLLen)
	}
	imgs := []issueAttachment{{Name: "a.png", URL: canonicalAssetURLPlaceholder()}}
	if got, want := attachmentsSectionLen(imgs), len(renderAttachmentsSection(imgs)); got != want {
		t.Fatalf("attachmentsSectionLen = %d, rendered = %d", got, want)
	}
	img := issueAttachment{Name: "a.png", URL: canonicalAssetURLPlaceholder()}
	if baseLen := maxIssueBodyBytes - attachmentsSectionLen(imgs); !attachmentLineFits(baseLen, nil, img) {
		t.Error("a fitting image must fit")
	}
	if baseLen := maxIssueBodyBytes - attachmentsSectionLen(imgs) + 1; attachmentLineFits(baseLen, nil, img) {
		t.Error("an overflowing image must not fit")
	}
	body := appendAttachmentsSection("BASE", imgs)
	if !strings.HasPrefix(body, "BASE") || len(body) != len("BASE")+attachmentsSectionLen(imgs) {
		t.Errorf("appendAttachmentsSection changed the base body size accounting: %q", body)
	}
}

// Count the declarations Daemon could see even when Markdown would hide them.
var daemonBaseBranchLabel = regexp.MustCompile(`(?i)^base[ \t]+branch\b`)

func daemonBaseBranchDeclarations(body string) int {
	declarations := 0
	for line := range strings.SplitSeq(body, "\n") {
		if daemonBaseBranchLabel.MatchString(strings.TrimSpace(line)) {
			declarations++
		}
	}
	return declarations
}
