package github

import (
	"strings"
	"testing"
)

// readPRJSON is what a merged PR looks like through the installed
// `gh pr view --json` with mergeCommit: the actual merge commit is a
// separate object, distinct from the head and base oids.
const readPRJSON = `{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","baseRefOid":"bbb000","body":"Refs #7","state":"MERGED","isCrossRepository":false,"mergeCommit":{"oid":"mmm999"}}`

// TestReadPRDecodesActualMergeCommit proves the exact-number read
// requests the actual merge commit and decodes it as its own fact:
// distinct from both the PR head and the base, exactly as the platform
// reported (#992).
func TestReadPRDecodesActualMergeCommit(t *testing.T) {
	fakeBin(t, fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository,mergeCommit,body*", "0", readPRJSON + "\\n", ""})
	pr, err := testHost(t).ReadPR(t.Context(), "7", "12")
	if err != nil {
		t.Fatal(err)
	}
	if pr.ID != "12" || pr.Head != "aaa111" || pr.Base != "bbb000" || pr.BaseBranch != "main" {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if pr.MergeCommit != "mmm999" {
		t.Fatalf("actual merge commit not decoded: %+v", pr)
	}
	if pr.MergeCommit == pr.Head || pr.MergeCommit == pr.Base {
		t.Fatalf("merge commit must be its own fact, not head or base: %+v", pr)
	}
	if !pr.Merged || pr.Closed {
		t.Fatalf("merged state lost: %+v", pr)
	}
}

// TestReadPRMergeCommitAbsentWhenProviderOmitsIt: an open PR (or any PR
// the provider reports without mergeCommit) must read back with an empty
// merge commit — never inferred from head or base (#992).
func TestReadPRMergeCommitAbsentWhenProviderOmitsIt(t *testing.T) {
	for name, doc := range map[string]string{
		"null":     strings.Replace(readPRJSON, `"mergeCommit":{"oid":"mmm999"}`, `"mergeCommit":null`, 1),
		"absent":   strings.Replace(readPRJSON, `,"mergeCommit":{"oid":"mmm999"}`, ``, 1),
		"openPR":   strings.NewReplacer(`"state":"MERGED"`, `"state":"OPEN"`, `"mergeCommit":{"oid":"mmm999"}`, `"mergeCommit":null`).Replace(readPRJSON),
		"emptyOid": strings.Replace(readPRJSON, `"oid":"mmm999"`, `"oid":""`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			fakeBin(t, fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository,mergeCommit,body*", "0", doc + "\\n", ""})
			pr, err := testHost(t).ReadPR(t.Context(), "7", "12")
			if err != nil {
				t.Fatal(err)
			}
			if pr.MergeCommit != "" {
				t.Fatalf("merge commit must stay absent, got %q", pr.MergeCommit)
			}
		})
	}
}

// TestReadPRMergeCommitPassesThroughVerbatim: a provider value that is
// not a commit (for example a placeholder like "pending") is decoded
// verbatim, never cleaned up into absence — downstream verification
// compares against real SHAs and fails safely on it (#992).
func TestReadPRMergeCommitPassesThroughVerbatim(t *testing.T) {
	fakeBin(t, fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository,mergeCommit,body*", "0", strings.Replace(readPRJSON, `"oid":"mmm999"`, `"oid":"pending"`, 1) + "\\n", ""})
	pr, err := testHost(t).ReadPR(t.Context(), "7", "12")
	if err != nil {
		t.Fatal(err)
	}
	if pr.MergeCommit != "pending" {
		t.Fatalf("provider value must pass through verbatim, got %q", pr.MergeCommit)
	}
}

// TestReadPRExactNumberIdentity: the number is the identity. A PR from
// another repository, or one that does not reference this issue, reads
// as absent — same gate as Lookup (#992).
func TestReadPRExactNumberIdentity(t *testing.T) {
	for name, doc := range map[string]string{
		"crossRepository": strings.Replace(readPRJSON, `"isCrossRepository":false`, `"isCrossRepository":true`, 1),
		"otherIssue":      strings.Replace(readPRJSON, "Refs #7", "Refs #70", 1),
		"noIssue":         strings.Replace(readPRJSON, "Refs #7", "no reference", 1),
	} {
		t.Run(name, func(t *testing.T) {
			fakeBin(t, fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository,mergeCommit,body*", "0", doc + "\\n", ""})
			pr, err := testHost(t).ReadPR(t.Context(), "7", "12")
			if err != nil {
				t.Fatal(err)
			}
			if pr.ID != "" || pr.Branch != "" || pr.MergeCommit != "" {
				t.Fatalf("unrelated PR must read as absent: %+v", pr)
			}
		})
	}
}

// TestReadPRCommandFailure: a transient read error propagates; it never
// decides (#992).
func TestReadPRCommandFailure(t *testing.T) {
	fakeBin(t, fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository,mergeCommit,body*", "1", "", "gh: Could not resolve to a PullRequest"})
	if _, err := testHost(t).ReadPR(t.Context(), "7", "12"); err == nil || !strings.Contains(err.Error(), "Could not resolve") {
		t.Fatalf("expected the command failure to propagate: %v", err)
	}
}
