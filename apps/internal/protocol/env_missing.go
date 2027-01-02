package protocol

// Issue #1025 wave 1: the minimal additive shared wire and evidence
// contract for the Runner queue verifier and the Server queue settlement.
// This wave pins only the data and validation primitives; the Runner's
// queue execution, the Server's persistence/settlement/dispatch wiring and
// the acceptance runs belong to later waves.
//
// Issue #1024 wave 1 extends the same contract to ordinary claims: the
// same EnvMissing fact may describe a proved gap on a normal task, bound
// to the ordinary lease instead of a queue synthesis. Scope names which
// dispatch a report belongs to. Scope emptiness keeps the #1025 queue
// wire byte-for-byte, so older producers and readers never change, and
// every queue rule stays on the queue scope alone. The transport and the
// receipt stay exactly the existing ones: a task-scoped gap rides the
// ordinary authenticated finish with status "wait" exactly as a queue
// gap does, and nothing here creates a state, a flow or a switch.
//
// Handoff evidence stays where it already lives: saved development
// progress travels through the existing Result.Head / progress contract
// (Job.Progress), so a task gap found after work started never claims a
// lossless recovery by itself — the report names only the gap, and the
// confirmed commits and evidence remain the existing progress facts the
// Server already verifies. Nothing here exempts a result: a task-scoped
// report is a bounded diagnostic fact for the Server's later settlement
// waves, and unproved shapes keep the conservative handling.
//
// Two facts travel, on two different transports:
//
//   - EnvMissing rides an authenticated queue result (Result.EnvMissing,
//     additive: older results omit it). It carries a *proved* pre-start
//     gap — always derived from a typed execprep.MissingError, never from
//     an exit status or error text. It binds the gap to the lease's exact
//     candidate/baseline, to the synthesized commit the run actually
//     checked (with its tree OID, so the Server can reproduce the merge
//     independently via its own tree comparison), and to the exact formal
//     check that could not start. The lease's claim key itself is never
//     duplicated here: the authenticated result transport alone binds the
//     report to its lease.
//   - EnvObservation rides the authenticated claim poll (ClaimPoll,
//     additive). It lets the Server recognize an unchanged incompatible
//     environment across polls: machine identity stays the lease's
//     authenticated RunnerID — the observation itself is evidence about
//     the environment, never an identity.
//
// A queued result never duplicates its raw claim credential: the
// authenticated result transport alone binds the report to its lease's
// claim key, and the Server settlement re-derives the binding from the
// carried Base/Head/CandidateBase/SynthTree and check identity.
//
// No field here grants an exemption by itself. A stage value is a bounded
// diagnostic fact only: spec or provision stages never excuse a result
// automatically, and a cancellation or a real interruption must never be
// reported as EnvMissing — unproved cases stay unproved and keep the
// current conservative handling.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// EnvStage values name the preparation phase a proved pre-start gap comes
// from. This list is the single authoritative wire vocabulary; execprep
// aliases its own Stage constants to these values. A stage is a
// diagnostic fact, never an exemption: settlement semantics stay on the
// Server side of the contract.
const (
	EnvStageSpec         = "spec"          // the requested version is not a usable release
	EnvStageHostEntry    = "host-entry"    // trusted host lookup found no tool or a compatible family lacks the requested entry
	EnvStageCache        = "cache"         // the managed tool cache is unconfigured or was refused
	EnvStageReleasePath  = "release-path"  // the planned or acquired release path could not be inspected
	EnvStageWriteGuard   = "write-guard"   // the caller's sandbox guard refused a release directory
	EnvStageProvision    = "provision"     // Acquire failed before a release existed
	EnvStageValidate     = "validate"      // the acquired release failed validation
	EnvStageReleaseEntry = "release-entry" // the release ships no executable for the requested command
	EnvStageNPM          = "npm"           // the selected Node distribution's bundled npm cannot satisfy/verify hard npm constraints

	// Task-only pre-start stages (#1024): the Runner's own preparation
	// before a Team starts, on an ordinary claim. A queue producer never
	// emits them and the queue settlement never admits them.
	EnvStageGit     = "git"     // local Git is unusable for this claim
	EnvStageCLI     = "cli"     // a required external CLI could not start
	EnvStageSandbox = "sandbox" // the Runner's isolation is unusable
	EnvStageTmpDir  = "tmpdir"  // the worktree temp directory is not writable
)

// ValidEnvStage reports whether s is a wire stage value. An unknown stage
// makes the whole report unproved: it is never extended by guessing.
func ValidEnvStage(s string) bool {
	switch s {
	case EnvStageSpec, EnvStageHostEntry, EnvStageCache, EnvStageReleasePath,
		EnvStageWriteGuard, EnvStageProvision, EnvStageValidate,
		EnvStageReleaseEntry, EnvStageNPM,
		EnvStageGit, EnvStageCLI, EnvStageSandbox, EnvStageTmpDir:
		return true
	}
	return false
}

// envStageTaskOnly reports whether s is one of the #1024 task-only
// pre-start stages. They exist only on the task scope; a queue-scope
// report carrying one is malformed and stays unproved.
func envStageTaskOnly(s string) bool {
	switch s {
	case EnvStageGit, EnvStageCLI, EnvStageSandbox, EnvStageTmpDir:
		return true
	}
	return false
}

// Scope values name the dispatch a report belongs to. The empty value is
// the #1025 queue scope and stays the default: existing producers omit
// the field and existing readers see exactly the old wire.
const (
	EnvScopeQueue = "queue"
	EnvScopeTask  = "task"
)

// EnvMissingArgvDigest is the shared digest of one formal check's exact
// argv. Runner and Server compute it identically over the configured
// check, so the raw argv — which may name private paths or wrappers —
// never travels the wire, while a changed command still changes the
// identity and forces a fresh judgment.
func EnvMissingArgvDigest(argv []string) string {
	h := sha256.New()
	for _, a := range argv {
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// EnvMissing is one proved pre-start missing-prerequisite fact from a
// merge-queue re-verification or, since #1024, from an ordinary claim.
// Every field is evidence the Server can
// check against its own records; the zero value is never sent. The
// machine identity is the lease's authenticated RunnerID on the transport;
// the Job.Claim is deliberately not duplicated here, because the result is
// archived as JSON.
//
// Scope (#1024) names the dispatch this report belongs to: empty or
// "queue" is the merge-queue re-verification with the full synthesis
// binding below; "task" is an ordinary claim bound to its lease only.
type EnvMissing struct {
	// Scope is the dispatch the report belongs to. Empty keeps the old
	// queue wire byte-for-byte; an unknown value makes the whole report
	// unproved.
	Scope string `json:"scope,omitempty"`
	// Base is the dispatch baseline and Head the carried candidate head
	// exactly as the lease stated them. CandidateBase echoes the
	// directive's reviewed candidate baseline. All three let the Server
	// bind the report to the round it belongs to.
	Base          string `json:"base"`
	Head          string `json:"head"`
	CandidateBase string `json:"candidate_base"`
	// Synth is the exact synthesized commit this run checked, and
	// SynthTree its tree OID. The Server independently reproduces the
	// merge tree from its own lease base+head and compares: a mismatched
	// tree means the report does not describe the queue's synthesis. Each
	// resumed run must synthesize and re-check its own exact commit; an
	// earlier run's commit is never adopted.
	Synth     string `json:"synth"`
	SynthTree string `json:"synth_tree"`
	// CheckIndex is the zero-based index of the configured project check
	// that could not start, and ArgvDigest the EnvMissingArgvDigest of
	// that check's exact configured argv. The raw argv stays off the wire.
	CheckIndex int    `json:"check_index"`
	ArgvDigest string `json:"argv_digest"`
	// Tool, Version and Stage are the family, target release version and
	// preparation phase the typed gap names, verbatim from the
	// execprep.MissingError. Tool may be empty when no managed family
	// matched; Version may be empty when the refusal preceded any version
	// choice. Stage is a diagnostic fact, never an exemption.
	Tool    string `json:"tool,omitempty"`
	Version string `json:"version,omitempty"`
	Stage   string `json:"stage"`
	// CacheUnconfigured is the proved positive marker that the cache-stage
	// refusal means the managed tool cache configuration itself is absent
	// (the typed execprep gap proved it after CurrentlyMissingTool). It is
	// set only from the real typed cache-unconfigured failure; it is never
	// inferred from an omitted configuration, an empty cache digest or any
	// other stage, and Valid rejects it outside the cache stage. A blank
	// GoBuildCache config is a managed default, never unconfigured.
	CacheUnconfigured bool `json:"cache_unconfigured,omitempty"`
	// Cause is the bounded, redacted single-line gap text exactly as the
	// typed error rendered it. It is evidence for humans; the machine
	// identity of the gap is the typed field set above.
	Cause string `json:"cause"`
	// Platform is the Runner process's actual runtime platform observed at
	// the gap. It is evidence for display and change detection, never an
	// identity: it cannot distinguish two machines on the same platform.
	Platform RunnerPlatform `json:"platform"`
}

// envMissingCauseLimit bounds the carried cause line; it matches the
// typed error's own bound, so a well-formed producer never trips it.
const envMissingCauseLimit = 512

// envMissingFieldLimit bounds the short identity fields.
const envMissingFieldLimit = 128

// Valid reports whether the report is structurally sound enough for the
// Server to treat the gap as proved. Anything invalid — including an
// unknown stage, a malformed OID, an unknown scope or an unknown platform
// — stays unproved and keeps the conservative handling; it is never
// repaired by inference. The binding rules are per scope: the queue scope
// requires the full synthesis and check binding, the task scope binds to
// the ordinary lease (Base always, Head when the claim carried one) and
// names a check only when the gap interrupted one.
func (m *EnvMissing) Valid() bool {
	if m == nil {
		return false
	}
	switch m.Scope {
	case "", EnvScopeQueue:
		return m.validQueue()
	case EnvScopeTask:
		return m.validTask()
	}
	return false
}

// validEnvGapCommon checks the facts every scope shares: a valid stage,
// the bounded, redacted cause line and the observed platform.
func (m *EnvMissing) validEnvGapCommon() bool {
	if !ValidEnvStage(m.Stage) {
		return false
	}
	if m.CacheUnconfigured && m.Stage != EnvStageCache {
		// The positive unconfigured proof exists only at the cache stage;
		// anywhere else it is a malformed or hostile report.
		return false
	}
	if !validEnvObservationToken(m.Version) {
		return false
	}
	if m.Cause == "" || len(m.Cause) > envMissingCauseLimit ||
		strings.ContainsAny(m.Cause, "\n\r") || !isPrintableLine(m.Cause) {
		return false
	}
	return !m.Platform.Unknown()
}

// validQueue is the #1025 rule, unchanged: every binding field is a full
// OID, the check identity is mandatory, and the tool vocabulary stays the
// fixed managed-family list. Task-only stages are malformed here: a queue
// producer never emits them and the queue settlement must never see them.
func (m *EnvMissing) validQueue() bool {
	for _, oid := range []string{m.Base, m.Head, m.CandidateBase, m.Synth, m.SynthTree} {
		if !GitOID(oid) {
			return false
		}
	}
	if m.CheckIndex < 0 || len(m.ArgvDigest) != 64 || !isLowerHex(m.ArgvDigest) {
		return false
	}
	if envStageTaskOnly(m.Stage) || !validEnvTool(m.Tool) {
		return false
	}
	return m.validEnvGapCommon()
}

// validTask is the #1024 ordinary-claim rule. The lease's Base is always
// known and always present; Head is the claim's last saved SHA and stays
// empty on a first claim or before anything started. The queue-only
// synthesis binding must be absent. A report names a configured check
// only when the gap interrupted one: that is exactly a non-empty argv
// digest, with any non-negative check index. An empty digest always means
// no named check, so index 0 without a digest is a pre-start gap, never
// check 0. The tool names the managed family or, for the task-only
// stages, the one external command that could not start — a single
// bounded token, never a path or argv.
func (m *EnvMissing) validTask() bool {
	if !GitOID(m.Base) {
		return false
	}
	if m.Head != "" && !GitOID(m.Head) {
		return false
	}
	for _, oid := range []string{m.CandidateBase, m.Synth, m.SynthTree} {
		if oid != "" {
			return false
		}
	}
	if m.CheckIndex < 0 {
		return false
	}
	if m.ArgvDigest == "" {
		if m.CheckIndex != 0 {
			return false
		}
	} else if len(m.ArgvDigest) != 64 || !isLowerHex(m.ArgvDigest) {
		return false
	}
	if m.Tool != "" && !validEnvTool(m.Tool) {
		// A task-only tool names the one external command that could not
		// start: a single bounded token, never a path or argv.
		if strings.ContainsAny(m.Tool, "/\\") || !validEnvObservationToken(m.Tool) {
			return false
		}
	}
	return m.validEnvGapCommon()
}

func isLowerHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// validEnvObservationToken reports whether a short identity field is a
// safe single token: bounded, single-line, no control characters or
// whitespace that could smuggle extra fields into a diagnostic.
func validEnvObservationToken(s string) bool {
	if len(s) > envMissingFieldLimit {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

func isPrintableLine(s string) bool {
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// validEnvTool reports whether t names a managed family on the wire. The
// list is fixed here so a hostile value can never widen it.
func validEnvTool(t string) bool {
	return ValidEnvTool(t)
}

// ValidEnvTool reports whether t names one of the fixed managed families
// (or is empty). The Server uses it to bind a task-scope report's tool
// to the stage it names, so the judgment cannot drift from the wire's
// own vocabulary.
func ValidEnvTool(t string) bool {
	return t == "" || t == "go" || t == "node"
}

// EnvToolFact is one managed family's observed environment fact. Version
// is the probed host version (absent when none was proved), Sibling the
// opaque digest token of the supported sibling entry executables observed
// beside the probed host binary (absent when no host binary was proved,
// so a repaired gofmt/npm sibling still changes the observation without
// any version change), and Cache the opaque digest token of the family's
// configured managed cache root (absent when nothing was proved: unknown,
// unreadable or listing-overflow). A blank GoBuildCache config resolves to
// the installation's managed default and is configured, never unconfigured;
// the positive unconfigured proof travels only on EnvMissing.CacheUnconfigured,
// from the real typed cache-unconfigured failure. All are bounded tokens:
// never paths, never binary content, never times, never process identities.
type EnvToolFact struct {
	Tool    string `json:"tool"`
	Version string `json:"version,omitempty"`
	Sibling string `json:"sibling,omitempty"`
	Cache   string `json:"cache,omitempty"`
}

// EnvObservation is the optional environment evidence a Runner may attach
// to one claim poll. The Server binds it to the lease the poll opens, so
// the lease's authenticated RunnerID stays the machine identity; the
// observation only tells that identity's environment apart across polls.
// Actual derivation on the Runner and use in settlement are later waves.
type EnvObservation struct {
	Platform RunnerPlatform `json:"platform"`
	Tools    []EnvToolFact  `json:"tools,omitempty"`
}

// Valid reports whether the observation carries only well-formed facts.
// An invalid observation is ignored entirely: it never degrades a machine
// identity or invents a fact.
func (o *EnvObservation) Valid() bool {
	if o == nil || o.Platform.Unknown() {
		return false
	}
	seen := map[string]bool{}
	for _, f := range o.Tools {
		if !validEnvTool(f.Tool) || f.Tool == "" {
			return false
		}
		if seen[f.Tool] {
			return false
		}
		seen[f.Tool] = true
		if f.Version != "" && !validEnvObservationToken(f.Version) {
			return false
		}
		if !validObservationDigest(f.Sibling) || !validObservationDigest(f.Cache) {
			return false
		}
	}
	return true
}

// validObservationDigest accepts only a bounded lower-hex digest token or
// full absence. Any other shape makes the whole observation invalid: a
// hostile or malformed token is never repaired by inference.
func validObservationDigest(s string) bool {
	return s == "" || (isLowerHex(s) && len(s) <= 64)
}

// ClaimPoll is the optional JSON body of one authenticated claim poll.
// Every field is additive: an older Runner sends no body at all and an
// older Server ignores an unknown one.
type ClaimPoll struct {
	// EnvObservation optionally describes the polling Runner's
	// environment as of this poll. See EnvObservation.
	EnvObservation *EnvObservation `json:"env_observation,omitempty"`
}
