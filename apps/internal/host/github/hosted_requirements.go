package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A required check must supply an actual success from the required source.
// Check the branch's expected contexts as well as GitHub's judgment of the
// entries that have reported for this PR.
func requiredChecks(required branchRequirements, roll prRollup) error {
	present := map[string]bool{}
	seenSkipped := map[string]bool{}
	var skipped []string
	var conclusion string
	for _, c := range roll.checks {
		if *c.Required {
			name := c.checkName()
			if c.skipped() && !seenSkipped[name] {
				if len(skipped) == 0 {
					conclusion = c.Conclusion
				}
				skipped = append(skipped, name)
				seenSkipped[name] = true
			}
			present[name] = true
		}
	}
	if len(skipped) > 0 {
		return &ciStateError{job: skipped[0], jobs: skipped, state: "interrupted", cause: "is required but did not succeed (" + conclusion + ")"}
	}
	var missing []string
	for name := range required.required {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return &ciStateError{job: missing[0], jobs: missing, state: "pending", cause: "is not reported by GitHub from an accepted source"}
	}
	// A required review and unreported required checks can coexist. The
	// check gate cannot pass while the classic policy remains unreadable.
	if required.unreadableProtection {
		return &ciStateError{job: "merge state", state: "pending",
			cause:    "cannot verify required checks because classic branch protection is unreadable by this credential",
			waitText: "当前凭据无法读取经典分支保护的必需检查清单，请核对读取所需的 admin 权限后恢复"}
	}
	return nil
}

// ghGQLCheck is one node of the PR-scoped status check rollup read by
// GraphQL. Unlike the pr view rollup it carries, per entry, whether GitHub
// itself judges the entry required for this PR — the authoritative
// requiredness for classic branch protection, rulesets and GitHub-App-
// pinned requirements alike, which the REST rollup cannot report.
type ghGQLCheck struct {
	CheckSuite struct {
		WorkflowRun struct {
			Workflow struct{ Name string }
		}
	}
	ghCheck
	Required *bool `json:"isRequired"`
}

// prRollup is the PR-scoped requiredness read's result: every reported
// rollup entry with the platform's own requiredness judgment.
type prRollup struct {
	checks []ghGQLCheck
}

// prRollupQuery is the PR-scoped requiredness read verified live against
// github.com with an ordinary repo-scoped credential: per rollup entry of
// exactly this PR, the platform's own isRequired judgment (which resolves
// classic protection, rulesets and GitHub-App-pinned requirements alike,
// keyed to this PR's base-branch requirements by the PR number) and the
// commit the reports actually belong to.
const prRollupQuery = "query($after:String,$name:String!,$number:Int!,$owner:String!){" +
	"repository(owner:$owner,name:$name){pullRequest(number:$number){headRefOid baseRefName " +
	"statusCheckRollup{commit{oid} contexts(first:100,after:$after){nodes{" +
	"__typename ... on StatusContext{context state isRequired(pullRequestNumber:$number)} " +
	"... on CheckRun{name status conclusion checkSuite{workflowRun{workflow{name}}} isRequired(pullRequestNumber:$number)}}" +
	"pageInfo{hasNextPage endCursor}}}}}}"

// maxRollupPages bounds how many rollup pages the requiredness read
// follows (100 entries each) before the read fails instead of guessing.
const maxRollupPages = 10

// prCheckRollup reads the PR's status check rollup with per-entry
// requiredness, following pagination up to maxRollupPages. GraphQL-level
// errors surface with their message; the phase names the read.
func (h *Host) prCheckRollup(ctx context.Context, pr protocol.PR) (prRollup, error) {
	owner, name, ok := strings.Cut(h.project.Repo, "/")
	if !ok || owner == "" || name == "" {
		return prRollup{}, &failure{phase: "read pr required checks", cause: "project repo is not owner/name"}
	}
	var roll prRollup
	cursor := ""
	for page := 0; ; page++ {
		args := []string{"api", "graphql", "-f", "query=" + prRollupQuery,
			"-F", "owner=" + owner, "-F", "name=" + name, "-F", "number=" + pr.ID}
		if cursor != "" {
			args = append(args, "-f", "after="+cursor)
		}
		out, err := h.gh(ctx, "read pr required checks", args...)
		if err != nil {
			return prRollup{}, err
		}
		var body struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						Head              string `json:"headRefOid"`
						Base              string `json:"baseRefName"`
						StatusCheckRollup *struct {
							Commit struct {
								OID string `json:"oid"`
							} `json:"commit"`
							Contexts struct {
								Nodes    []ghGQLCheck `json:"nodes"`
								PageInfo struct {
									HasNextPage bool   `json:"hasNextPage"`
									EndCursor   string `json:"endCursor"`
								} `json:"pageInfo"`
							} `json:"contexts"`
						} `json:"statusCheckRollup"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &body); err != nil {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "unparsable PR rollup response"}
		}
		pagePR := body.Data.Repository.PullRequest
		if pagePR.Head != pr.Head {
			return roll, &failure{phase: "read pr required checks", cause: "missing or changed PR head"}
		}
		if pagePR.Base != h.project.Base {
			return roll, &failure{phase: "read pr required checks", cause: "missing or changed PR target branch"}
		}
		if pagePR.StatusCheckRollup == nil {
			if page == 0 {
				return roll, nil
			}
			return prRollup{}, &failure{phase: "read pr required checks", cause: "status check rollup disappeared during pagination"}
		}
		if pagePR.StatusCheckRollup.Commit.OID != pr.Head {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "missing or changed rollup commit"}
		}
		rollup := pagePR.StatusCheckRollup.Contexts
		if rollup.Nodes == nil {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "missing status check entries"}
		}
		for _, c := range rollup.Nodes {
			if c.Required == nil || c.checkName() == "" {
				return prRollup{}, &failure{phase: "read pr required checks", cause: "incomplete check requiredness"}
			}
		}
		roll.checks = append(roll.checks, rollup.Nodes...)
		if !rollup.PageInfo.HasNextPage {
			return roll, nil
		}
		if page+1 >= maxRollupPages {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "PR check rollup exceeds the read bound"}
		}
		if rollup.PageInfo.EndCursor == "" {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "rollup pagination returned no cursor"}
		}
		cursor = rollup.PageInfo.EndCursor
	}
}

// branchRequiredChecks identifies requirements that have not reported. The
// ordinary branch read exposes classic protection without admin access.
// Use the dedicated status-check endpoint only when the ordinary response
// leaves a protected branch's policy unknown.
type branchRequirements struct {
	required             map[string]bool
	unreadableProtection bool
}

type classicStatusChecks struct {
	Contexts         []string `json:"contexts"`
	EnforcementLevel string   `json:"enforcement_level"`
}

func (h *Host) branchRequiredChecks(ctx context.Context) (branchRequirements, error) {
	req := branchRequirements{required: map[string]bool{}}
	base := url.PathEscape(h.project.Base)
	branchPath := "repos/" + h.project.Repo + "/branches/" + base
	out, err := h.gh(ctx, "read required checks", "api", branchPath)
	if err != nil {
		return req, err
	}
	var branch struct {
		Protected  *bool `json:"protected"`
		Protection *struct {
			Enabled *bool                `json:"enabled"`
			Checks  *classicStatusChecks `json:"required_status_checks"`
		} `json:"protection"`
	}
	if err := json.Unmarshal([]byte(out), &branch); err != nil || branch.Protected == nil {
		return req, &failure{phase: "read required checks", cause: "incomplete branch protection response"}
	}
	if err := h.readRulesetChecks(ctx, base, *branch.Protected, req.required); err != nil {
		return req, err
	}
	if !*branch.Protected {
		return req, nil
	}
	if p := branch.Protection; p != nil {
		if p.Enabled != nil && !*p.Enabled || p.Checks != nil && p.Checks.EnforcementLevel == "off" {
			return req, nil
		}
		if p.Checks != nil && p.Checks.Contexts != nil {
			for _, name := range p.Checks.Contexts {
				req.required[name] = true
			}
			return req, nil
		}
	}
	out, err = h.gh(ctx, "read required checks", "api", branchPath+"/protection/required_status_checks")
	if err != nil {
		if strings.Contains(errString(err), "HTTP 404") {
			req.unreadableProtection = true
			return req, nil
		}
		return req, err
	}
	var checks classicStatusChecks
	if err := json.Unmarshal([]byte(out), &checks); err != nil || checks.Contexts == nil {
		return req, &failure{phase: "read required checks", cause: "incomplete required status checks response"}
	}
	for _, name := range checks.Contexts {
		req.required[name] = true
	}
	return req, nil
}

func (h *Host) readRulesetChecks(ctx context.Context, base string, protected bool, required map[string]bool) error {
	const pageSize = 100
	const rulesetsUnavailable = "Upgrade to GitHub Pro or make this repository public to enable this feature. (HTTP 403)"
	for page := 1; page <= maxRollupPages; page++ {
		path := fmt.Sprintf("repos/%s/rules/branches/%s?per_page=%d&page=%d", h.project.Repo, base, pageSize, page)
		out, err := h.gh(ctx, "read required checks", "api", path)
		if err != nil {
			// On private repositories whose plan does not include rulesets,
			// GitHub reports that specific feature limitation instead of an
			// empty list. A generic permission error is still a failed read.
			if page == 1 && !protected && strings.HasSuffix(errString(err), rulesetsUnavailable) {
				return nil
			}
			return err
		}
		var rules []struct {
			Type       string `json:"type"`
			Parameters struct {
				RequiredStatusChecks []struct {
					Context string `json:"context"`
				} `json:"required_status_checks"`
			} `json:"parameters"`
		}
		if err := json.Unmarshal([]byte(out), &rules); err != nil || rules == nil {
			return &failure{phase: "read required checks", cause: "unparsable branch rules response"}
		}
		for _, r := range rules {
			if r.Type != "required_status_checks" {
				continue
			}
			if len(r.Parameters.RequiredStatusChecks) == 0 {
				return &failure{phase: "read required checks", cause: "status check rule lists no required checks"}
			}
			for _, c := range r.Parameters.RequiredStatusChecks {
				if c.Context == "" {
					return &failure{phase: "read required checks", cause: "status check rule omits the check context"}
				}
				required[c.Context] = true
			}
		}
		if len(rules) < pageSize {
			return nil
		}
	}
	return &failure{phase: "read required checks", cause: "branch rules exceed the read bound"}
}
