package dialog

import (
	"fmt"
	"regexp"
	"strings"
)

// CapabilityProposalScope is the explicit transport capability a caller
// declares on Request when it can carry and confirm a complete
// ProposalScope. Callers that omit it only understand the legacy single
// Draft/Confirm representation; Intake must not hand them a multi-item scope
// or execute only its first item.
const CapabilityProposalScope = "proposal_scope_v1"

// localIDPattern keeps proposal-local identities distinct from issue numbers:
// a dependency reference is a local ID inside one scope, never a guessed
// "#123" or bare number before the Server has created the issues.
var localIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)

// Per-item duplicate choices. The empty value leaves an item undecided when
// similar open issues exist; Duplicates always lists the candidates, while a
// confirmed reuse decision is recorded only by Decision == ProposalReuse
// with Reuse naming the selected candidate.
const (
	ProposalDecisionNew   = "new"
	ProposalDecisionReuse = "reuse"
)

// Proposal is one complete issue contract inside a proposed scope.
// LocalID names it within the scope; DependsOn references other proposals in
// the same scope by LocalID. RequestID and Duplicates are populated once
// Intake materializes the proposal for preview/confirmation; RequestID is a
// create idempotency key, never an issue number or creation receipt.
// Decision and Reuse preserve a resolved per-item duplicate choice alongside
// undecided items across later clarification rounds, while Duplicates alone
// always remains the candidate list.
type Proposal struct {
	KeepIgnored bool        `json:"keep_ignored,omitempty"`
	LocalID     string      `json:"local_id"`
	RequestID   string      `json:"request_id,omitempty"`
	Title       string      `json:"title"`
	Body        string      `json:"body"`
	DependsOn   []string    `json:"depends_on,omitempty"`
	Duplicates  []Duplicate `json:"duplicates,omitempty"`
	Decision    string      `json:"decision,omitempty"`
	Reuse       string      `json:"reuse,omitempty"`
}

// ProposalScope is one or more complete proposals agreed for the same scope.
// Item order is display order only; DependsOn carries the actual dependency
// relation. Version binds a preview confirmation to the exact scope shown to
// the proposer, and IssueDigest binds its duplicate judgment to the prepared
// snapshot; both are zero on a raw model proposal. A scope is discussion
// context only: it proves neither start authorization nor issue creation.
type ProposalScope struct {
	Version     int        `json:"version,omitempty"`
	IssueDigest string     `json:"issue_digest,omitempty"`
	Items       []Proposal `json:"items"`
}

// Validate checks the structural completeness of a proposal scope: unique
// local IDs, complete title/body contracts, dependencies that reference
// known local IDs (not guessed issue numbers), and an acyclic dependency
// graph. It does not validate duplicate candidates against a project
// snapshot, which belongs to the Intake duplicate check.
func (s ProposalScope) Validate() error {
	if len(s.Items) == 0 {
		return fmt.Errorf("提案范围不能为空")
	}
	if s.Version < 0 {
		return fmt.Errorf("提案范围版本不能为负数")
	}
	byID := make(map[string]int, len(s.Items))
	for i, p := range s.Items {
		if !localIDPattern.MatchString(p.LocalID) {
			return fmt.Errorf("第 %d 项缺少有效的本地标识", i+1)
		}
		if _, dup := byID[p.LocalID]; dup {
			return fmt.Errorf("提案本地标识 %q 重复", p.LocalID)
		}
		if err := ValidateIssueDraft(p.Title, p.Body); err != nil {
			return fmt.Errorf("提案 %q 不完整: %w", p.LocalID, err)
		}
		for _, dup := range p.Duplicates {
			if strings.TrimSpace(dup.ID) == "" {
				return fmt.Errorf("提案 %q 的重复候选缺少工单编号", p.LocalID)
			}
		}
		switch p.Decision {
		case "", ProposalDecisionNew:
			if p.Reuse != "" {
				return fmt.Errorf("提案 %q 未选择沿用，却给出了沿用编号", p.LocalID)
			}
		case ProposalDecisionReuse:
			if p.KeepIgnored {
				return fmt.Errorf("沿用已有工单不能改变忽略标签")
			}
			if p.Reuse == "" {
				return fmt.Errorf("提案 %q 选择了沿用，但缺少沿用的工单编号", p.LocalID)
			}
			matched := false
			for _, dup := range p.Duplicates {
				if dup.ID == p.Reuse {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("提案 %q 要沿用的 Issue %q 不在候选重复项中", p.LocalID, p.Reuse)
			}
		default:
			return fmt.Errorf("提案 %q 的重复项决定无效: %q", p.LocalID, p.Decision)
		}
		byID[p.LocalID] = i
	}
	for _, p := range s.Items {
		seen := make(map[string]bool, len(p.DependsOn))
		for _, dep := range p.DependsOn {
			if !localIDPattern.MatchString(dep) {
				return fmt.Errorf("提案 %q 的依赖引用 %q 不是本地标识：不得猜测工单编号", p.LocalID, dep)
			}
			if dep == p.LocalID {
				return fmt.Errorf("提案 %q 不能依赖自身", p.LocalID)
			}
			if _, ok := byID[dep]; !ok {
				return fmt.Errorf("提案 %q 的依赖引用 %q 不在本次范围内", p.LocalID, dep)
			}
			if seen[dep] {
				return fmt.Errorf("提案 %q 重复依赖 %q", p.LocalID, dep)
			}
			seen[dep] = true
		}
	}
	const (
		unvisited = iota
		visiting
		visited
	)
	state := make(map[string]int, len(s.Items))
	var stack []string
	var visit func(id string) error
	visit = func(id string) error {
		switch state[id] {
		case visiting:
			cycle := append(append([]string(nil), stack...), id)
			for i, cur := range cycle {
				if cur == id {
					cycle = cycle[i:]
					break
				}
			}
			return fmt.Errorf("提案依赖存在循环: %s", strings.Join(cycle, " -> "))
		case visited:
			return nil
		}
		state[id] = visiting
		stack = append(stack, id)
		idx := byID[id]
		for _, dep := range s.Items[idx].DependsOn {
			if err := visit(dep); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = visited
		return nil
	}
	for _, p := range s.Items {
		if err := visit(p.LocalID); err != nil {
			return err
		}
	}
	return nil
}

// Supports reports whether the caller explicitly declared one additive
// transport capability on this request. Matching is exact; an empty or
// unknown capability is not supported.
func (q Request) Supports(capability string) bool {
	if capability == "" {
		return false
	}
	for _, c := range q.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// SupportsProposalScope reports whether this caller can understand a
// ProposalScope response and confirm it as a whole.
func (q Request) SupportsProposalScope() bool {
	return q.Supports(CapabilityProposalScope)
}
