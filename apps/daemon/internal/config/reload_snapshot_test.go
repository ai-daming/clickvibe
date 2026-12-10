package config

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func mustLoadStartup(t *testing.T, document string) Config {
	t.Helper()
	cfg, err := Load(writeTempConfig(t, document))
	if err != nil {
		t.Fatalf("startup config: %v", err)
	}
	return cfg
}

func mustSnapshot(t *testing.T, document string, baseline Config) HotSettings {
	t.Helper()
	settings, err := ReloadSnapshot(writeTempConfig(t, document), baseline)
	if err != nil {
		t.Fatalf("ReloadSnapshot: %v", err)
	}
	return settings
}

// queueOf is a small accessor so queue assertions stay readable.
func queueOf(t *testing.T, cfg Config, repo string) GitMergeQueue {
	t.Helper()
	base, ok := cfg.FindRepo(repo)
	if !ok || base.GitMergeQueue == nil {
		t.Fatalf("repo %s has no pinned queue in %+v", repo, cfg)
	}
	return *base.GitMergeQueue
}

func findBaseline(t *testing.T, settings HotSettings, repo string) Repo {
	t.Helper()
	if settings.Baseline == nil {
		t.Fatal("snapshot must carry a baseline")
	}
	base, ok := settings.Baseline.FindRepo(repo)
	if !ok {
		t.Fatalf("baseline lost repo %s", repo)
	}
	return base
}

func snapshotTestStartup(t *testing.T) Config {
	t.Helper()
	return mustLoadStartup(t, `{
		"node_id":"n","state_dir":"/tmp/s","git_merge_queue_max_checks":6,
		"defaults":{"protected_paths":["startup/**"],"protected_branches":["main"],"authorized_responders":["alice"]},
		"repos":[
			{"repo":"acme/queued","git_merge_queue":{"remote":"/git/q.git","check_command":"go test ./...","batch_size":8,"parallel_checks":3}},
			{"repo":"acme/plain"},
			{"repo":"acme/off","enabled":false,"git_merge_queue":{"remote":"/git/off.git","check_command":"off-check","batch_size":2,"parallel_checks":1}}
		]}`)
}

// TestReloadSnapshotResolvesHotFieldsAgainstBaseline pins the full resolution
// semantics: defaults inheritance with explicit empty lists, pinned membership
// and queue remote/enablement, live queue tuning preserved on omitted or zero
// members, defaults reaching repos the file omits, and file caps for unknown
// repos recorded without adopting the repo.
func TestReloadSnapshotResolvesHotFieldsAgainstBaseline(t *testing.T) {
	startup := snapshotTestStartup(t)
	settings := mustSnapshot(t, `{
		"max_concurrent_tasks":5,"max_concurrent_pi_turns":2,"git_merge_queue_max_checks":9,
		"defaults":{"protected_paths":["reload/**"],"protected_branches":["release/*"],"authorized_responders":["bob"]},
		"repos":[
			{"repo":"acme/queued","git_merge_queue":{"remote":"/elsewhere.git","check_command":"make check"}},
		{"repo":"acme/plain","protected_paths":[],"protected_branches":null,"max_active_tasks":3},
			{"repo":"acme/stranger","max_active_tasks":2,"git_merge_queue":{"remote":"/x.git","check_command":"nope","batch_size":999}}
		]}`, startup)

	if settings.Capacity != 5 || settings.MaxConcurrentPiTurns != 2 ||
		!maps.Equal(settings.RepoCaps, map[string]int{"acme/queued": 0, "acme/plain": 3, "acme/stranger": 2}) {
		t.Fatalf("node settings = %+v", settings)
	}
	next := *settings.Baseline
	if len(next.Repos) != 3 || next.MaxConcurrentTasks != 5 || next.MaxConcurrentPiTurns != 2 || next.GitMergeQueueMaxChecks != 9 {
		t.Fatalf("baseline envelope = %+v (%d repos)", next, len(next.Repos))
	}

	// The queue-enabled repo takes the new command; the full block follows
	// the startup defaults for omitted tuning, and the remote stays pinned.
	queued := findBaseline(t, settings, "acme/queued")
	if !slices.Equal(queued.ProtectedPaths, []string{"reload/**"}) ||
		!slices.Equal(queued.ProtectedBranches, []string{"release/*"}) ||
		!slices.Equal(queued.AuthorizedResponders, []string{"bob"}) || !queued.Enabled {
		t.Fatalf("queued policy lists = %+v", queued)
	}
	if queue := queueOf(t, next, "acme/queued"); queue != (GitMergeQueue{
		Remote: "/git/q.git", CheckCommand: "make check", BatchSize: DefaultGitMergeQueueBatch, ParallelChecks: DefaultGitMergeQueueParallelChecks,
	}) {
		t.Fatalf("queued queue tuning = %+v", queue)
	}

	// Explicit empty lists clear inherited values; null lists inherit; the
	// entry cap applies to the published baseline.
	plain := findBaseline(t, settings, "acme/plain")
	if plain.ProtectedPaths == nil || len(plain.ProtectedPaths) != 0 || plain.MaxActiveTasks != 3 ||
		!slices.Equal(plain.ProtectedBranches, []string{"release/*"}) ||
		!slices.Equal(plain.AuthorizedResponders, []string{"bob"}) || plain.GitMergeQueue != nil {
		t.Fatalf("plain policy lists = %+v", plain)
	}

	// The startup-disabled repo keeps its pinned queue untouched, while the
	// defaults lists still reach it, and its file cap reloads to unlimited.
	off := findBaseline(t, settings, "acme/off")
	if !slices.Equal(off.ProtectedPaths, []string{"reload/**"}) || off.Enabled || off.MaxActiveTasks != 0 {
		t.Fatalf("off repo = %+v", off)
	}
	if queue := queueOf(t, next, "acme/off"); queue != (GitMergeQueue{
		Remote: "/git/off.git", CheckCommand: "off-check", BatchSize: 2, ParallelChecks: 1,
	}) {
		t.Fatalf("off queue tuning changed: %+v", queue)
	}
}

// TestReloadSnapshotQueuePreservationMatrix pins every queue-block shape on
// a startup queue-enabled repo: absent and null blocks, remote-only and
// sparse tune edits preserve the live tuning, while a full block that
// re-specifies the command follows the startup defaults for omitted or zero
// tuning.
func TestReloadSnapshotQueuePreservationMatrix(t *testing.T) {
	live := GitMergeQueue{Remote: "/git/q.git", CheckCommand: "go test ./...", BatchSize: 8, ParallelChecks: 3}
	check := func(name, entry string, want GitMergeQueue) {
		t.Helper()
		cfg := snapshotTestStartup(t)
		settings := mustSnapshot(t, `{"max_concurrent_tasks":4,"repos":[`+entry+`]}`, cfg)
		if got := queueOf(t, *settings.Baseline, "acme/queued"); got != want {
			t.Fatalf("%s: queue = %+v, want %+v", name, got, want)
		}
	}
	check("absent block", `{"repo":"acme/queued"}`, live)
	check("null block", `{"repo":"acme/queued","git_merge_queue":null}`, live)
	check("remote-only sparse edit", `{"repo":"acme/queued","git_merge_queue":{"remote":"/new.git"}}`, live)
	check("sparse batch edit keeps omitted live fields", `{"repo":"acme/queued","git_merge_queue":{"batch_size":6}}`,
		GitMergeQueue{Remote: "/git/q.git", CheckCommand: "go test ./...", BatchSize: 6, ParallelChecks: 3})
	check("sparse parallel edit keeps omitted live fields", `{"repo":"acme/queued","git_merge_queue":{"parallel_checks":9}}`,
		GitMergeQueue{Remote: "/git/q.git", CheckCommand: "go test ./...", BatchSize: 8, ParallelChecks: 9})
	check("zero tuning with null command stays sparse", `{"repo":"acme/queued","git_merge_queue":{"remote":"/new.git","batch_size":0,"parallel_checks":0,"check_command":null}}`, live)
	check("command-only full edit follows startup defaults", `{"repo":"acme/queued","git_merge_queue":{"check_command":"make lint"}}`,
		GitMergeQueue{Remote: "/git/q.git", CheckCommand: "make lint", BatchSize: DefaultGitMergeQueueBatch, ParallelChecks: DefaultGitMergeQueueParallelChecks})
	check("full edit zero batch follows startup default", `{"repo":"acme/queued","git_merge_queue":{"check_command":"c3","batch_size":0}}`,
		GitMergeQueue{Remote: "/git/q.git", CheckCommand: "c3", BatchSize: DefaultGitMergeQueueBatch, ParallelChecks: DefaultGitMergeQueueParallelChecks})
	check("full tuning edit", `{"repo":"acme/queued","git_merge_queue":{"check_command":"c4","batch_size":12,"parallel_checks":7}}`,
		GitMergeQueue{Remote: "/git/q.git", CheckCommand: "c4", BatchSize: 12, ParallelChecks: 7})
}

// TestReloadSnapshotRecomputesListsFromCurrentFile pins the repeated-read
// contract: every successful reload recomputes the three file-backed lists
// from the current file alone, so deleting a member from both the repo entry
// and the defaults block removes the stale rule instead of keeping the prior
// list. Queue tuning and enablement survive the same chain untouched.
func TestReloadSnapshotRecomputesListsFromCurrentFile(t *testing.T) {
	cfg := snapshotTestStartup(t)
	first := mustSnapshot(t, `{
		"max_concurrent_tasks":4,
		"defaults":{"protected_paths":["one/**"],"protected_branches":["release/*"],"authorized_responders":["alice"]},
		"repos":[{"repo":"acme/plain","protected_paths":["two/**"],"protected_branches":null}]
	}`, cfg)
	plain := findBaseline(t, first, "acme/plain")
	if !slices.Equal(plain.ProtectedPaths, []string{"two/**"}) ||
		!slices.Equal(plain.ProtectedBranches, []string{"release/*"}) ||
		!slices.Equal(plain.AuthorizedResponders, []string{"alice"}) {
		t.Fatalf("first reload plain lists = %+v", plain)
	}
	// acme/queued is absent from the file and still managed: the current
	// defaults reach it.
	queued := findBaseline(t, first, "acme/queued")
	if !slices.Equal(queued.ProtectedPaths, []string{"one/**"}) {
		t.Fatalf("first reload removed-repo paths = %#v", queued.ProtectedPaths)
	}

	// The second reload deletes every list member: with neither the repo
	// entry nor the defaults block setting them, the empty startup default
	// applies and the prior values do not survive.
	second := mustSnapshot(t, `{"max_concurrent_tasks":4,"repos":[{"repo":"acme/plain"}]}`, *first.Baseline)
	plain = findBaseline(t, second, "acme/plain")
	if plain.ProtectedPaths != nil || plain.ProtectedBranches != nil ||
		plain.AuthorizedResponders == nil || len(plain.AuthorizedResponders) != 0 {
		t.Fatalf("second reload kept stale lists: paths=%#v branches=%#v responders=%#v",
			plain.ProtectedPaths, plain.ProtectedBranches, plain.AuthorizedResponders)
	}
	queued = findBaseline(t, second, "acme/queued")
	if queued.ProtectedPaths != nil || queued.AuthorizedResponders == nil || len(queued.AuthorizedResponders) != 0 {
		t.Fatalf("second reload kept stale removed-repo lists: %#v %#v", queued.ProtectedPaths, queued.AuthorizedResponders)
	}
	// Queue tuning and enablement survive the same chain untouched.
	if queue := queueOf(t, *second.Baseline, "acme/queued"); queue != (GitMergeQueue{
		Remote: "/git/q.git", CheckCommand: "go test ./...", BatchSize: 8, ParallelChecks: 3,
	}) {
		t.Fatalf("queue tuning did not survive the reload chain: %+v", queue)
	}
}

// TestReloadSnapshotIgnoresIrrelevantQueueConfig verifies that queue config
// for startup-disabled, queue-less and unknown repos never rejects the
// snapshot and never enables or retunes a queue.
func TestReloadSnapshotIgnoresIrrelevantQueueConfig(t *testing.T) {
	cfg := snapshotTestStartup(t)
	settings := mustSnapshot(t, `{"max_concurrent_tasks":4,"repos":[
		{"repo":"acme/off","git_merge_queue":{"check_command":"new-cmd","batch_size":50,"parallel_checks":20}},
		{"repo":"acme/plain","git_merge_queue":{"remote":"/x.git","check_command":"enable-attempt","batch_size":9}},
		{"repo":"acme/stranger","git_merge_queue":{"check_command":"","batch_size":0}}
	]}`, cfg)
	next := *settings.Baseline
	if queue := queueOf(t, next, "acme/off"); queue.CheckCommand != "off-check" || queue.BatchSize != 2 || queue.ParallelChecks != 1 {
		t.Fatalf("disabled repo queue retuned: %+v", queue)
	}
	if plain, _ := next.FindRepo("acme/plain"); plain.GitMergeQueue != nil {
		t.Fatalf("queue-less repo adopted a queue: %+v", plain.GitMergeQueue)
	}
	if _, ok := next.FindRepo("acme/stranger"); ok {
		t.Fatal("unknown repo was adopted into the baseline")
	}
	if got := settings.RepoCaps["acme/stranger"]; got != 0 {
		t.Fatalf("unknown repo cap = %d, want recorded 0", got)
	}
}

// TestReloadSnapshotValidatesResolvedReposWithStartupRules verifies that the
// whole snapshot validates against the startup conventions and that one bad
// applicable field rejects everything with a bounded, field-named, single-line
// diagnostic that never echoes raw input.
func TestReloadSnapshotValidatesResolvedReposWithStartupRules(t *testing.T) {
	cfg := snapshotTestStartup(t)
	const marker = "reload-secret-marker"
	for _, spec := range []struct{ name, entry, wantField string }{
		{"batch too large", `"git_merge_queue":{"check_command":"ok","batch_size":999}`, "batch_size must be between 1 and 128"},
		{"batch negative", `"git_merge_queue":{"check_command":"ok","batch_size":-1}`, "batch_size"},
		{"parallel out of range", `"git_merge_queue":{"check_command":"ok","parallel_checks":33}`, "parallel_checks"},
		{"parallel wrong type", `"git_merge_queue":{"check_command":"ok","parallel_checks":"three"}`, "parallel_checks"},
		{"blank command", `"git_merge_queue":{"check_command":""}`, "nonblank"},
		{"whitespace command", `"git_merge_queue":{"check_command":"` + strings.Repeat(" ", 200) + `"}`, "nonblank"},
		{"command wrong type", `"git_merge_queue":{"check_command":42,"batch_size":"` + marker + `"}`, "check_command"},
		{"queue wrong shape", `"git_merge_queue":[],"protected_paths":["` + marker + `"]`, "git_merge_queue must be an object"},
		{"invalid resolved path", `"protected_paths":["secret/[abc"]`, "protected_paths[0]"},
		{"bad responders type", `"authorized_responders":"` + marker + `"`, "authorized_responders"},
	} {
		t.Run(spec.name, func(t *testing.T) {
			path := writeTempConfig(t, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":9,"repos":[{"repo":"acme/queued",`+spec.entry+`}]}`)
			settings, err := ReloadSnapshot(path, cfg)
			if err == nil || settings.Capacity != 0 || settings.Baseline != nil || settings.RepoCaps != nil {
				t.Fatalf("invalid snapshot accepted: %+v, err = %v", settings, err)
			}
			detail := ""
			if err != nil {
				detail = err.Error()
			}
			if !strings.Contains(detail, "repos[0]") || !strings.Contains(detail, spec.wantField) {
				t.Fatalf("diagnostic = %q, want repos[0] and %q", detail, spec.wantField)
			}
			if len(detail) > 200 || strings.ContainsAny(detail, "\r\n") || strings.Contains(detail, marker) {
				t.Fatalf("expected a bounded, single-line, redacted cause, got %q", detail)
			}
		})
	}
}

// TestReloadSnapshotNodeQueueMaxFollowsStartupDefault verifies the node
// merge-queue check budget: omission and null resolve to the shared startup
// default, so a repeated read after a custom cap resets it; a present value
// applies and validates with the startup range.
func TestReloadSnapshotNodeQueueMaxFollowsStartupDefault(t *testing.T) {
	cfg := snapshotTestStartup(t) // startup config sets a custom budget of 6
	first := mustSnapshot(t, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":9,"max_concurrent_pi_turns":2}`, cfg)
	if first.Baseline.GitMergeQueueMaxChecks != 9 || first.Baseline.MaxConcurrentPiTurns != 2 {
		t.Fatalf("custom budget read = %d/%d, want 9/2", first.Baseline.GitMergeQueueMaxChecks, first.Baseline.MaxConcurrentPiTurns)
	}
	// The repeated read omits the member: the snapshot resets to the shared
	// startup default instead of keeping the prior custom value, and the
	// omitted Pi turn limit resets to its shared default as well.
	second := mustSnapshot(t, `{"max_concurrent_tasks":4}`, *first.Baseline)
	if second.Baseline.GitMergeQueueMaxChecks != DefaultGitMergeQueueMaxChecks {
		t.Fatalf("omitted budget = %d, want startup default %d", second.Baseline.GitMergeQueueMaxChecks, DefaultGitMergeQueueMaxChecks)
	}
	if second.Baseline.MaxConcurrentPiTurns != defaultMaxConcurrentPiTurns {
		t.Fatalf("omitted Pi turns = %d, want startup default %d", second.Baseline.MaxConcurrentPiTurns, defaultMaxConcurrentPiTurns)
	}
	third := mustSnapshot(t, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":null}`, *second.Baseline)
	if third.Baseline.GitMergeQueueMaxChecks != DefaultGitMergeQueueMaxChecks {
		t.Fatalf("null budget = %d, want startup default %d", third.Baseline.GitMergeQueueMaxChecks, DefaultGitMergeQueueMaxChecks)
	}
	if settings := mustSnapshot(t, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":1}`, cfg); settings.Baseline.GitMergeQueueMaxChecks != 1 {
		t.Fatal("present queue max must apply")
	}
	for _, value := range []string{"0", "-1", "257", `"9"`, "1.5"} {
		path := writeTempConfig(t, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":`+value+`}`)
		settings, err := ReloadSnapshot(path, cfg)
		if err == nil || settings.Baseline != nil || !strings.Contains(err.Error(), "git_merge_queue_max_checks must be between 1 and 256") {
			t.Fatalf("queue max %s: settings = %+v, err = %v", value, settings, err)
		}
	}
}

// TestReloadSnapshotSkipsMalformedQueueOnIrrelevantRepos pins the relevance
// ordering: a malformed queue value on a startup-disabled or queue-less repo
// is skipped before decoding, so it never prevents the other hot changes in
// the same snapshot from applying.
func TestReloadSnapshotSkipsMalformedQueueOnIrrelevantRepos(t *testing.T) {
	cfg := snapshotTestStartup(t)
	settings := mustSnapshot(t, `{"max_concurrent_tasks":4,
		"defaults":{"protected_paths":["kept/**"]},
		"repos":[
			{"repo":"acme/off","git_merge_queue":42},
			{"repo":"acme/plain","git_merge_queue":[],"protected_paths":["plain/**"]}
		]}`, cfg)
	off := findBaseline(t, settings, "acme/off")
	if queue := queueOf(t, *settings.Baseline, "acme/off"); queue.CheckCommand != "off-check" || queue.BatchSize != 2 {
		t.Fatalf("disabled repo queue retuned: %+v", queue)
	}
	if !slices.Equal(off.ProtectedPaths, []string{"kept/**"}) {
		t.Fatalf("disabled repo lists did not apply: %#v", off.ProtectedPaths)
	}
	plain := findBaseline(t, settings, "acme/plain")
	if plain.GitMergeQueue != nil || !slices.Equal(plain.ProtectedPaths, []string{"plain/**"}) {
		t.Fatalf("queue-less repo changed or lost its list edit: %+v", plain)
	}
}

// TestReloadSnapshotRejectsMalformedDefaultsShape verifies the full loader
// rejects a non-null non-object defaults block with a bounded field cause —
// silently ignoring it would let the empty fallback remove protection —
// while null stays tolerated and the narrow historical API keeps accepting
// the same document.
func TestReloadSnapshotRejectsMalformedDefaultsShape(t *testing.T) {
	cfg := snapshotTestStartup(t)
	for _, shape := range []string{"42", `"x"`, "[]", "true"} {
		path := writeTempConfig(t, `{"max_concurrent_tasks":4,"defaults":`+shape+`,"repos":[]}`)
		settings, err := ReloadSnapshot(path, cfg)
		detail := ""
		if err != nil {
			detail = err.Error()
		}
		if err == nil || settings.Baseline != nil || detail != "config: defaults must be a JSON object" || len(detail) > 200 || strings.ContainsAny(detail, "\r\n") {
			t.Fatalf("defaults %s: settings = %+v, err = %v", shape, settings, err)
		}
	}
	// Null stays equivalent to an absent block.
	settings := mustSnapshot(t, `{"max_concurrent_tasks":4,"defaults":null}`, cfg)
	if settings.Baseline == nil || settings.Baseline.GitMergeQueueMaxChecks != DefaultGitMergeQueueMaxChecks {
		t.Fatalf("null defaults rejected: %+v, %v", settings.Baseline, settings)
	}
	// The narrow historical API keeps its tolerance for the same documents.
	narrow := writeTempConfig(t, `{"node_id":"n","state_dir":"/tmp/s","max_concurrent_tasks":4,"defaults":42,"repos":[]}`)
	if capacity, err := ReloadCapacity(narrow); err != nil || capacity != 4 {
		t.Fatalf("narrow loader tolerance changed: capacity = %d, err = %v", capacity, err)
	}
	if got, err := ReloadSettings(narrow); err != nil || got.Capacity != 4 {
		t.Fatalf("ReloadSettings tolerance changed: %+v, %v", got, err)
	}
}

// TestReloadSnapshotKeepsIdentityAndDupValidation pins the narrow loader's
// repo identity contract inside the snapshot parser.
func TestReloadSnapshotKeepsIdentityAndDupValidation(t *testing.T) {
	cfg := snapshotTestStartup(t)
	path := writeTempConfig(t, `{"max_concurrent_tasks":4,"repos":[{"repo":"not-owner"}]}`)
	if settings, err := ReloadSnapshot(path, cfg); err == nil || settings.Baseline != nil ||
		!strings.Contains(err.Error(), "repos[0].repo must be a valid owner/name") {
		t.Fatalf("invalid identity accepted: %+v, %v", settings, err)
	}
	path = writeTempConfig(t, `{"max_concurrent_tasks":4,"repos":[{"repo":"acme/queued"},{"repo":"ACME/QUEUED"}]}`)
	if settings, err := ReloadSnapshot(path, cfg); err == nil || settings.Baseline != nil ||
		!strings.Contains(err.Error(), "repos[1].repo duplicates") {
		t.Fatalf("duplicate accepted: %+v, %v", settings, err)
	}
	path = writeTempConfig(t, `{"max_concurrent_tasks":4,"repos":[{"repo":"acme/queued","max_active_tasks":-2}]}`)
	if settings, err := ReloadSnapshot(path, cfg); err == nil || !strings.Contains(err.Error(), "repos[0]: max_active_tasks must be a nonnegative integer") {
		t.Fatalf("negative cap accepted: %+v, %v", settings, err)
	}
}

// TestReloadSnapshotDoesNotMutateBaselineInput verifies the parser publishes
// a private deep copy of the hot members and that resolved repos never alias
// shared defaults slices.
func TestReloadSnapshotDoesNotMutateBaselineInput(t *testing.T) {
	cfg := snapshotTestStartup(t)
	before := queueOf(t, cfg, "acme/queued")
	plainBefore, _ := cfg.FindRepo("acme/plain")
	settings := mustSnapshot(t, `{"max_concurrent_tasks":4,
		"defaults":{"protected_paths":["shared/**"]},
		"repos":[
			{"repo":"acme/queued","git_merge_queue":{"check_command":"mutated","batch_size":100}},
			{"repo":"acme/plain","protected_paths":["changed/**"]}
		]
	}`, cfg)
	if settings.Baseline == nil {
		t.Fatal("baseline missing")
	}
	if after := queueOf(t, cfg, "acme/queued"); after != before {
		t.Fatalf("startup baseline mutated: %+v", after)
	}
	plain, _ := cfg.FindRepo("acme/plain")
	if !slices.Equal(plain.ProtectedPaths, plainBefore.ProtectedPaths) {
		t.Fatalf("startup protected paths mutated: %#v", plain.ProtectedPaths)
	}
	// Both the defaults-inherited and the removed-repo copies are private:
	// mutating one repo's slice leaves the others intact.
	next := *settings.Baseline
	queued, _ := next.FindRepo("acme/queued")
	if !slices.Equal(queued.ProtectedPaths, []string{"shared/**"}) {
		t.Fatalf("queued paths = %#v, want inherited defaults", queued.ProtectedPaths)
	}
	queued.ProtectedPaths[0] = "local-mutation"
	off, _ := next.FindRepo("acme/off")
	if !slices.Equal(off.ProtectedPaths, []string{"shared/**"}) {
		t.Fatalf("snapshot repos alias shared slices: %#v", off.ProtectedPaths)
	}
}
