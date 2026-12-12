package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// reloadRepoDoc narrows one repos[] entry of a reload file to the members a
// hot snapshot can apply. Identity and the file cap keep the narrow loader's
// shape; list members stay raw so omission, null and an explicit array can
// be told apart, and the queue block distinguishes absence from an object.
type reloadRepoDoc struct {
	Repo                 string          `json:"repo"`
	MaxActiveTasks       activeTasksCap  `json:"max_active_tasks"`
	ProtectedPaths       json.RawMessage `json:"protected_paths"`
	ProtectedBranches    json.RawMessage `json:"protected_branches"`
	AuthorizedResponders json.RawMessage `json:"authorized_responders"`
	GitMergeQueue        json.RawMessage `json:"git_merge_queue"`
}

// reloadQueueDoc narrows one git_merge_queue object. Members stay raw so an
// explicit blank command or zero tuning can be told apart from omission.
type reloadQueueDoc struct {
	Remote         json.RawMessage `json:"remote"`
	CheckCommand   json.RawMessage `json:"check_command"`
	BatchSize      json.RawMessage `json:"batch_size"`
	ParallelChecks json.RawMessage `json:"parallel_checks"`
}

// hotLists carries the explicit list members of the reload defaults block.
// nil means the member was omitted or null, so managed repos keep their live
// value; a non-nil slice (including empty) replaces the inherited value.
type hotLists struct {
	ProtectedPaths       []string
	ProtectedBranches    []string
	AuthorizedResponders []string
}

// ReloadSnapshot reads one reload file and resolves every hot-reloadable
// field against baseline, the effective configuration the process currently
// runs (the startup config until the first publication). The result carries
// a complete immutable Baseline for ApplyHotSettings:
//
//   - Node capacity and the Pi turn limit follow the legacy reload rules:
//     an omitted value resolves to its shared startup default (3 and 4) and
//     a present value validates with the startup rules. Both resolved values
//     are carried into the snapshot baseline. git_merge_queue_max_checks
//     follows the shared startup default DefaultGitMergeQueueMaxChecks on
//     omission or null, so a repeated read after a custom cap resets it, and
//     a present value validates with the startup 1–256 range.
//   - protected_paths, protected_branches and authorized_responders are
//     recomputed from the current file on every successful reload with the
//     startup inheritance semantics: an explicit repo list, including the
//     empty one, replaces; an omitted or null list inherits the reload
//     defaults; and with neither present the empty startup default applies,
//     so removing a member from the file drops its stale value. The defaults
//     block also reaches managed repos the file omits, keeping them managed.
//   - git_merge_queue tuning applies only to managed repos that are enabled
//     and queue-enabled in the baseline; the queue remote and enablement
//     stay pinned. An absent or null queue block on any repo, including a
//     removed one, preserves the live tuning and enablement. A block that
//     re-specifies check_command is a full edit: an explicitly invalid
//     command, including a blank one, fails the snapshot, and omitted, null
//     or zero batch_size/parallel_checks follow the startup defaults
//     (DefaultGitMergeQueueBatch and DefaultGitMergeQueueParallelChecks). A
//     remote-only or sparse tune edit without a command preserves every
//     field it omits at its live value. Queue config on disabled, queue-less
//     or unknown repos is irrelevant to this process and never invalidates
//     the reload.
//
// Repo identity and file caps keep the narrow ReloadSettings contract, and
// membership, base branches, repo enablement and saved API override rows are
// never touched. One invalid applicable field rejects the entire snapshot
// with a bounded, single-line diagnostic naming the field and entry index;
// raw input is never echoed.
func ReloadSnapshot(path string, baseline Config) (HotSettings, error) {
	doc, capacity, err := readReloadDoc(path)
	if err != nil {
		return HotSettings{}, err
	}
	piTurns, err := parseMaxConcurrentPiTurns(doc.MaxConcurrentPiTurns)
	if err != nil {
		return HotSettings{}, err
	}
	backoff, err := parseExternalRetryBackoff(doc.ExternalRetryBackoff)
	if err != nil {
		return HotSettings{}, err
	}
	queueMax := DefaultGitMergeQueueMaxChecks
	if jsonMemberPresent(doc.GitMergeQueueMaxChecks) {
		var requested int
		if err := json.Unmarshal(doc.GitMergeQueueMaxChecks, &requested); err != nil || requested < 1 || requested > 256 {
			return HotSettings{}, fmt.Errorf("config: git_merge_queue_max_checks must be between 1 and 256")
		}
		queueMax = requested
	}
	lists, err := decodeReloadDefaults(doc.Defaults)
	if err != nil {
		return HotSettings{}, err
	}
	var entries []json.RawMessage
	if len(doc.Repos) != 0 {
		if err := json.Unmarshal(doc.Repos, &entries); err != nil {
			return HotSettings{}, fmt.Errorf("config: repos must be an array")
		}
	}
	caps := make(map[string]int, len(entries))
	next := cloneBaseline(baseline)
	next.MaxConcurrentTasks = capacity
	next.MaxConcurrentPiTurns = piTurns
	next.GitMergeQueueMaxChecks = queueMax
	next.ExternalRetryBackoff = backoff
	for i, data := range entries {
		var entry reloadRepoDoc
		if err := json.Unmarshal(data, &entry); err != nil {
			if errors.Is(err, ErrInvalidMaxActiveTasks) {
				return HotSettings{}, fmt.Errorf("config: repos[%d]: %w", i, err)
			}
			return HotSettings{}, fmt.Errorf("config: repos[%d] must identify a repo", i)
		}
		key := canonicalRepoKey(entry.Repo)
		if err := validateRepoComponents(key); err != nil {
			return HotSettings{}, fmt.Errorf("config: repos[%d].repo must be a valid owner/name", i)
		}
		if _, exists := caps[key]; exists {
			return HotSettings{}, fmt.Errorf("config: repos[%d].repo duplicates an earlier entry", i)
		}
		caps[key] = 0
		if entry.MaxActiveTasks.value != nil {
			caps[key] = *entry.MaxActiveTasks.value
		}
		idx := slices.IndexFunc(next.Repos, func(r Repo) bool { return canonicalRepoKey(r.Repo) == key })
		if idx < 0 {
			// Membership is pinned at startup: a repo the baseline does not
			// manage cannot be adopted, so its policy and queue config are
			// irrelevant and only the file cap is recorded.
			continue
		}
		updated, err := overlayRepoEntry(next.Repos[idx], entry, lists)
		if err != nil {
			return HotSettings{}, fmt.Errorf("config: repos[%d]: %w", i, err)
		}
		updated.MaxActiveTasks = caps[key]
		next.Repos[idx] = updated
	}
	for i := range next.Repos {
		key := canonicalRepoKey(next.Repos[i].Repo)
		if _, recorded := caps[key]; recorded {
			continue // present entries resolved above
		}
		// The historical file-cap contract replaces the whole cap set: a
		// managed repo the file omits reloads to an unlimited baseline cap.
		// Every other hot field keeps its live value except members the
		// reload defaults explicitly set.
		next.Repos[i].MaxActiveTasks = 0
		next.Repos[i] = overlayRepoDefaults(next.Repos[i], lists)
	}
	return HotSettings{Capacity: capacity, RepoCaps: caps, MaxConcurrentPiTurns: piTurns,
		ExternalRetryBackoff: backoff, Baseline: &next}, nil
}

// overlayRepoEntry resolves one present reload entry onto the live baseline
// repo. File-backed lists are recomputed from the current file; queue tuning
// merges into the pinned live queue. The resolved repo is validated with the
// startup conventions before the snapshot may be published.
func overlayRepoEntry(live Repo, entry reloadRepoDoc, defaults hotLists) (Repo, error) {
	updated := live
	paths, err := decodeHotList(entry.ProtectedPaths, "protected_paths")
	if err != nil {
		return Repo{}, err
	}
	applyHotList(&updated.ProtectedPaths, paths, defaults.ProtectedPaths, nil)
	branches, err := decodeHotList(entry.ProtectedBranches, "protected_branches")
	if err != nil {
		return Repo{}, err
	}
	applyHotList(&updated.ProtectedBranches, branches, defaults.ProtectedBranches, nil)
	responders, err := decodeHotList(entry.AuthorizedResponders, "authorized_responders")
	if err != nil {
		return Repo{}, err
	}
	applyHotList(&updated.AuthorizedResponders, responders, defaults.AuthorizedResponders, []string{})
	// Relevance precedes decoding: queue config on a startup-disabled,
	// queue-less or unknown repo shape is skipped entirely so a malformed
	// value there never invalidates the other hot changes in the snapshot.
	if live.Enabled && live.GitMergeQueue != nil {
		edit, err := decodeQueueEdit(entry.GitMergeQueue)
		if err != nil {
			return Repo{}, err
		}
		if edit != nil {
			merged, err := resolveQueueEdit(*live.GitMergeQueue, edit)
			if err != nil {
				return Repo{}, err
			}
			updated.GitMergeQueue = &merged
		}
	}
	if err := validateRepo(updated); err != nil {
		return Repo{}, err
	}
	return updated, nil
}

// overlayRepoDefaults applies the reload defaults' explicit list members to
// a managed repo the reload file omits, keeping it managed. Members the
// defaults do not set fall back to the empty startup default; queue tuning
// and enablement stay pinned.
func overlayRepoDefaults(live Repo, defaults hotLists) Repo {
	updated := live
	applyHotList(&updated.ProtectedPaths, nil, defaults.ProtectedPaths, nil)
	applyHotList(&updated.ProtectedBranches, nil, defaults.ProtectedBranches, nil)
	applyHotList(&updated.AuthorizedResponders, nil, defaults.AuthorizedResponders, []string{})
	return updated
}

// applyHotList resolves one file-backed list member with the startup
// inheritance semantics. An explicit list, including the empty one, wins;
// an omitted or null member inherits the reload defaults; and with neither
// present the empty startup default applies, so a member removed from the
// file drops its stale value instead of keeping the prior list. The fallback
// is cloned so resolved repos never alias shared defaults.
func applyHotList(dst *[]string, explicit, inherited, fallback []string) {
	switch {
	case explicit != nil:
		*dst = explicit
	case inherited != nil:
		*dst = cloneStrings(inherited)
	case fallback != nil:
		*dst = cloneStrings(fallback)
	default:
		*dst = nil
	}
}

// decodeReloadDefaults reads the explicit list members of the reload
// defaults block. Absent and null blocks contribute nothing; any other
// non-object shape is malformed and rejects the snapshot, because silently
// ignoring it would let the empty fallback remove protection that the
// operator meant to keep. The narrow loaders keep their historical tolerance.
func decodeReloadDefaults(raw json.RawMessage) (hotLists, error) {
	trimmed := bytes.TrimSpace(raw)
	var lists hotLists
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return lists, nil
	}
	if trimmed[0] != '{' {
		return hotLists{}, fmt.Errorf("config: defaults must be a JSON object")
	}
	var doc struct {
		ProtectedPaths       json.RawMessage `json:"protected_paths"`
		ProtectedBranches    json.RawMessage `json:"protected_branches"`
		AuthorizedResponders json.RawMessage `json:"authorized_responders"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return hotLists{}, fmt.Errorf("config: defaults must be an object")
	}
	for _, member := range []struct {
		raw   json.RawMessage
		dst   *[]string
		field string
	}{
		{doc.ProtectedPaths, &lists.ProtectedPaths, "protected_paths"},
		{doc.ProtectedBranches, &lists.ProtectedBranches, "protected_branches"},
		{doc.AuthorizedResponders, &lists.AuthorizedResponders, "authorized_responders"},
	} {
		values, err := decodeHotList(member.raw, member.field)
		if err != nil {
			return hotLists{}, fmt.Errorf("config: defaults.%w", err)
		}
		*member.dst = values
	}
	return lists, nil
}

// decodeHotList decodes one optional JSON string array. Absent and null
// members return nil so callers can distinguish inheritance from an explicit
// list; an explicitly empty array returns a non-nil empty slice.
func decodeHotList(raw json.RawMessage, field string) ([]string, error) {
	if !jsonMemberPresent(raw) {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal(bytes.TrimSpace(raw), &list); err != nil {
		return nil, fmt.Errorf("%s must be an array of strings", field)
	}
	return list, nil
}

// decodeQueueEdit returns nil for an absent or null git_merge_queue member,
// which preserves the live queue tuning and enablement. Callers must check
// startup relevance first: queue config on a startup-disabled, queue-less or
// unknown repo is skipped without decoding, so a malformed value there never
// invalidates the reload.
func decodeQueueEdit(raw json.RawMessage) (*reloadQueueDoc, error) {
	if !jsonMemberPresent(raw) {
		return nil, nil
	}
	var doc reloadQueueDoc
	if err := json.Unmarshal(bytes.TrimSpace(raw), &doc); err != nil {
		return nil, fmt.Errorf("git_merge_queue must be an object with remote, check_command, batch_size and parallel_checks members")
	}
	return &doc, nil
}

// resolveQueueEdit merges a present git_merge_queue object into the pinned
// live queue. The remote and queue enablement stay pinned. A block that
// re-specifies check_command is a full edit: an explicitly invalid command,
// including a blank one, fails, and omitted, null or zero batch/parallel
// follow the startup defaults rather than the live tuning. A remote-only or
// sparse tune edit without a command preserves every field it omits at its
// live value; an explicitly null check_command counts as omitted, so it is a
// sparse edit and keeps the live command, while an explicit blank string is
// an invalid value and fails. Present tuning validates with the startup
// ranges in both shapes.
func resolveQueueEdit(live GitMergeQueue, edit *reloadQueueDoc) (GitMergeQueue, error) {
	merged := live
	fallbackBatch, fallbackParallel := live.BatchSize, live.ParallelChecks
	if jsonMemberPresent(edit.CheckCommand) {
		var command string
		if err := json.Unmarshal(edit.CheckCommand, &command); err != nil {
			return GitMergeQueue{}, fmt.Errorf("git_merge_queue.check_command must be a string")
		}
		if strings.TrimSpace(command) == "" {
			return GitMergeQueue{}, fmt.Errorf("git_merge_queue.check_command must be a nonblank command")
		}
		// A full edit re-specifies the check, so omitted or zero tuning
		// follows the startup defaults instead of the live values.
		fallbackBatch = DefaultGitMergeQueueBatch
		fallbackParallel = DefaultGitMergeQueueParallelChecks
		merged.CheckCommand = command
	}
	batch, err := decodeQueueTuning(edit.BatchSize, "batch_size", 128, fallbackBatch)
	if err != nil {
		return GitMergeQueue{}, err
	}
	merged.BatchSize = batch
	parallel, err := decodeQueueTuning(edit.ParallelChecks, "parallel_checks", 32, fallbackParallel)
	if err != nil {
		return GitMergeQueue{}, err
	}
	merged.ParallelChecks = parallel
	return merged, nil
}

// decodeQueueTuning keeps the fallback tuning for an omitted, null or zero
// member and otherwise requires the startup validation range. The fallback
// is the live value for a sparse edit and the startup default for a full
// block that re-specifies the check command.
func decodeQueueTuning(raw json.RawMessage, field string, maxV, fallback int) (int, error) {
	if !jsonMemberPresent(raw) {
		return fallback, nil
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, fmt.Errorf("git_merge_queue.%s must be an integer", field)
	}
	if value == 0 {
		return fallback, nil
	}
	if value < 1 || value > maxV {
		return 0, fmt.Errorf("git_merge_queue.%s must be between 1 and %d", field, maxV)
	}
	return value, nil
}

// jsonMemberPresent reports whether a raw JSON member carries a value other
// than absence or null.
func jsonMemberPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) != 0 && !bytes.Equal(trimmed, []byte("null"))
}

// cloneBaseline deep-copies the hot members of a configuration so the
// published snapshot never aliases parser input or a prior baseline.
func cloneBaseline(cfg Config) Config {
	next := cfg
	next.Repos = append([]Repo(nil), cfg.Repos...)
	for i := range next.Repos {
		repo := &next.Repos[i]
		repo.ProtectedPaths = cloneStrings(repo.ProtectedPaths)
		repo.ProtectedBranches = cloneStrings(repo.ProtectedBranches)
		repo.AuthorizedResponders = cloneStrings(repo.AuthorizedResponders)
		if repo.GitMergeQueue != nil {
			queue := *repo.GitMergeQueue
			repo.GitMergeQueue = &queue
		}
	}
	return next
}

func cloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	clone := make([]string, len(values))
	copy(clone, values)
	return clone
}
