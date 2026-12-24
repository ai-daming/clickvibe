package server

// #640: retention preview, execution and reconciliation for issue
// artifacts. The preview and the sweep share ONE planner: every reason,
// earliest reliable reclaim time, action and byte estimate comes from the
// same authoritative state — the recorded references, the terminal end
// mark and the actual content on disk. There is no second policy store.
//
// Every execution persists a write-ahead batch record under
// artifactcleanup/: a crash between an action and its accounting is
// reconciled against the real disk state on startup, a repeated sweep of
// an already reclaimed digest releases zero bytes, and a failed
// verification keeps the recoverable original in place with a bounded,
// redacted failure recorded in the batch.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	artifactCleanupScope  = "server_artifact"
	artifactCleanupDir    = "artifactcleanup"
	artifactCleanupMaxRun = 64
)

type artifactPlanAction struct {
	digest   string
	action   string // "", "compress" or "reclaim"
	formal   bool
	category string
}

type artifactPlan struct {
	batch   p.CleanupBatch
	actions []artifactPlanAction
	err     error
}

// buildArtifactPlan is the single authoritative planner shared by the
// preview and the executor. block is non-empty when the issue itself is
// not safely reclaimable (active, not terminal, no reliable end time,
// reopened or an unreadable archive); every artifact is then listed as
// retained with no eligible time. A damaged protection directory is
// reported per entry and returned as the plan error — never silently
// treated as unprotected.
func (s *Server) buildArtifactPlan(m endMark, st artifactRefState, now time.Time, block string) artifactPlan {
	adir := s.artifactDir(m.Project, m.Issue)
	owner := m.Project + "#" + m.Issue
	plan := artifactPlan{batch: p.CleanupBatch{
		Batch:   token(),
		Scope:   artifactCleanupScope,
		Owner:   owner,
		Project: m.Project,
		Issue:   m.Issue,
		At:      now.UTC(),
		Entries: []p.CleanupEntry{},
	}}
	digests := make([]string, 0, len(st.Rels))
	for digest := range st.Rels {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		rels := append([]string(nil), st.Rels[digest]...)
		sort.Strings(rels)
		entry := p.CleanupEntry{
			Scope:          artifactCleanupScope,
			Owner:          owner,
			Target:         digest,
			Kind:           "artifact",
			Path:           strings.Join(rels, ","),
			EstimatedBytes: artifactContentBytes(adir, digest),
		}
		onlyOriginal := len(rels) > 0
		for _, rel := range rels {
			if !originalDigest(rel, digest) {
				onlyOriginal = false
				break
			}
		}
		if onlyOriginal {
			entry.Kind = "original"
		}
		act := artifactPlanAction{digest: digest}
		switch {
		case artifactKept(adir, digest):
			entry.Reason = "pinned"
		case st.Permanent[digest] != "":
			entry.Reason = st.Permanent[digest]
		case block != "":
			entry.Reason = block
		default:
			pending, err := artifactPendingReadonly(adir, digest)
			if err != nil {
				entry.Reason = "protection_unreadable"
				entry.Failure = Safe(err)
				if plan.err == nil {
					plan.err = fmt.Errorf("artifact %s protection: %w", digest, err)
				}
				break
			}
			if pending {
				entry.Reason = "unconfirmed_pending"
				break
			}
			formal, retention, category := artifactRefsRetention(rels)
			act.category = category
			if retention == 0 {
				entry.Reason = "unmanaged_legacy"
				break
			}
			status := artifactContentStatus(adir, digest)
			due := !now.Before(m.EndedAt.Add(retention))
			if formal {
				due = !now.Before(m.EndedAt.Add(artifactFormalKeep))
			}
			switch status {
			case "expired":
				entry.Reason = "already_expired"
			case "missing":
				entry.Reason = "artifact_missing"
				if due {
					entry.Action = "reclaim"
					act.action, act.formal, act.category = "reclaim", formal, category
				}
			case "corrupt":
				entry.Reason = "artifact_corrupt"
				entry.Failure = "artifact archive is corrupt"
				if due {
					entry.Action = "reclaim"
					act.action, act.formal, act.category = "reclaim", formal, category
				}
			default:
				if formal {
					if due {
						entry.Reason = "candidate_formal_expired"
					} else {
						entry.Reason = "candidate_formal_retention"
					}
				} else {
					if due {
						entry.Reason = "temporary_expired"
					} else {
						entry.Reason = "temporary_retention"
					}
				}
				eligible := m.EndedAt.Add(retention)
				if formal {
					eligible = m.EndedAt.Add(artifactFormalKeep)
				}
				e := eligible.UTC()
				entry.EligibleAt = &e
				if status != "expired" {
					if formal {
						if due {
							entry.Action = "reclaim"
							act.action, act.formal, act.category = "reclaim", formal, category
							entry.Reclaimable = status == "online" || status == "compressed"
						} else if !now.Before(m.EndedAt.Add(artifactFormalCompress)) && status == "online" {
							entry.Action = "compress"
							act.action, act.formal, act.category = "compress", formal, category
						}
					} else if due {
						entry.Action = "reclaim"
						act.action, act.formal, act.category = "reclaim", formal, category
						entry.Reclaimable = status == "online" || status == "compressed"
					}
				}
			}
		}
		if entry.EligibleAt != nil && entry.Action != "compress" {
			entry.EstimatedAllocatedBytes = physicalReclaimEstimate(artifactAllocationPaths(adir, digest, act.category))
		}
		plan.batch.Entries = append(plan.batch.Entries, entry)
		plan.actions = append(plan.actions, act)
	}
	var physical int64
	known := true
	for _, e := range plan.batch.Entries {
		if e.EligibleAt != nil {
			plan.batch.EstimatedBytes += e.EstimatedBytes
			if e.EstimatedAllocatedBytes == nil {
				known = false
			} else {
				physical += *e.EstimatedAllocatedBytes
			}
		}
	}
	if known {
		plan.batch.EstimatedAllocatedBytes = &physical
	}
	return plan
}

func artifactAllocationPaths(adir, digest, category string) []string {
	paths := []string{filepath.Join(adir, digest)}
	if artifactFormalCategories[category] {
		paths = artifactAllocationFootprint(adir, digest)
	}
	return paths
}

func artifactAllocationFootprint(adir, digest string) []string {
	return []string{filepath.Join(adir, digest), filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)}
}

// artifactIssueBlock returns the fixed reason an issue's artifacts must not
// be reclaimed right now, or "" when the terminal clock and decision are
// safe to plan against.
func (s *Server) artifactIssueBlock(project, issue string, m endMark, haveMark bool, d *decision) string {
	if l, ok := s.activeLease(project, issue); ok && l.Job.Claim != "" {
		return "issue_active"
	}
	if !haveMark {
		return "issue_not_terminal"
	}
	if m.EndedAt.IsZero() {
		return "end_time_unknown"
	}
	if d != nil && !terminalDecision(*d) {
		return "issue_not_terminal"
	}
	return ""
}

// ArtifactRetentionPreview builds the read-only preview of one issue's
// artifacts. It writes nothing, creates no lock file, calls no host and
// never changes retention state. The returned batch is derived in one
// pass by the same planner the sweep uses.
func (s *Server) ArtifactRetentionPreview(ctx context.Context, project, issue string) (p.CleanupBatch, error) {
	pr, ok := s.projects[project]
	if !ok || issue == "" {
		return p.CleanupBatch{}, os.ErrNotExist
	}
	m, haveMark := s.readIssueEnd(project, issue)
	now := s.now()
	if m.Project == "" {
		m.Project, m.Issue = project, issue
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return p.CleanupBatch{}, err
	}
	d, dErr := readDecision(ctx, pr, issue)
	if dErr != nil {
		d = decision{}
	}
	s.archive.Lock()
	a, have, archErr := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if have {
		if a.Project != project || a.Issue != issue {
			archErr = fmt.Errorf("archive scope mismatch")
		}
	}
	if archErr != nil {
		a = issueArchive{Project: project, Issue: issue}
	}
	state, refErr := s.collectArtifactRefState(project, issue, &a, &d)
	s.archive.Unlock()
	if refErr != nil {
		return p.CleanupBatch{}, refErr
	}
	block := s.artifactIssueBlock(project, issue, m, haveMark, &d)
	if archErr != nil {
		block = "archive_corrupt"
	}
	if dErr != nil && block == "" {
		block = "decision_unavailable"
	}
	plan := s.buildArtifactPlan(m, state, now, block)
	if archErr != nil {
		plan.batch.Failure = Safe(archErr)
	}
	if dErr != nil && archErr == nil {
		plan.batch.Failure = Safe(dErr)
	}
	return plan.batch, nil
}

// ArtifactRetentionBatches enumerates the issues with local artifact
// state — durable end marks and still-active/reopened origins that own an
// artifact directory — and builds their previews read-only. It is the
// single entry ledger's /api/storage retention section reuses.
func (s *Server) ArtifactRetentionBatches(ctx context.Context) []p.CleanupBatch {
	type key struct{ project, issue string }
	seen := map[key]bool{}
	keys := []key{}
	addKey := func(project, issue string) {
		if project == "" || issue == "" {
			return
		}
		if _, ok := s.projects[project]; !ok {
			return
		}
		k := key{project, issue}
		if seen[k] {
			return
		}
		seen[k] = true
		keys = append(keys, k)
	}
	files, err := os.ReadDir(filepath.Join(s.root, "ends"))
	if err == nil {
		names := make([]string, 0, len(files))
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".json") {
				names = append(names, f.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(s.root, "ends", name))
			if err != nil {
				continue
			}
			var m endMark
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			addKey(m.Project, m.Issue)
		}
	}
	// Active and reopened issues still hold protected artifacts: discover
	// them from their durable origin routing, but only when an artifact
	// directory exists so unrelated history adds no preview work.
	if origins, err := os.ReadDir(filepath.Join(s.root, "origins")); err == nil {
		for _, f := range origins {
			b, err := os.ReadFile(filepath.Join(s.root, "origins", f.Name()))
			if err != nil {
				continue
			}
			var o origin
			if json.Unmarshal(b, &o) != nil || o.Project == "" || o.Issue == "" {
				continue
			}
			if _, hosted := s.projects[o.Project]; !hosted {
				continue
			}
			if info, err := os.Lstat(s.artifactDir(o.Project, o.Issue)); err != nil || !info.IsDir() {
				continue
			}
			addKey(o.Project, o.Issue)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].project != keys[j].project {
			return keys[i].project < keys[j].project
		}
		return keys[i].issue < keys[j].issue
	})
	out := make([]p.CleanupBatch, 0, len(keys))
	for _, k := range keys {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		batch, err := s.ArtifactRetentionPreview(ctx, k.project, k.issue)
		if err != nil {
			out = append(out, p.CleanupBatch{
				Scope: artifactCleanupScope, Owner: k.project + "#" + k.issue,
				Project: k.project, Issue: k.issue, At: s.now().UTC(),
				Entries: []p.CleanupEntry{}, Failure: Safe(err),
			})
			continue
		}
		out = append(out, batch)
	}
	return out
}
