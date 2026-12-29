package protocol

// Issue #1025 wave 1: the minimal additive shared wire and evidence
// contract for the Runner queue verifier and the Server queue settlement.
// This wave pins only the data and validation primitives; the Runner's
// queue execution, the Server's persistence/settlement/dispatch wiring and
// the acceptance runs belong to later waves.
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
	EnvStageHostEntry    = "host-entry"    // a compatible host family binary lacks the requested sibling
	EnvStageCache        = "cache"         // the managed tool cache is unconfigured or was refused
	EnvStageReleasePath  = "release-path"  // the planned or acquired release path could not be inspected
	EnvStageWriteGuard   = "write-guard"   // the caller's sandbox guard refused a release directory
	EnvStageProvision    = "provision"     // Acquire failed before a release existed
	EnvStageValidate     = "validate"      // the acquired release failed validation
	EnvStageReleaseEntry = "release-entry" // the release ships no executable for the requested command
	EnvStageNPM          = "npm"           // the selected Node distribution's bundled npm cannot satisfy/verify hard npm constraints
)

// ValidEnvStage reports whether s is a wire stage value. An unknown stage
// makes the whole report unproved: it is never extended by guessing.
func ValidEnvStage(s string) bool {
	switch s {
	case EnvStageSpec, EnvStageHostEntry, EnvStageCache, EnvStageReleasePath,
		EnvStageWriteGuard, EnvStageProvision, EnvStageValidate,
		EnvStageReleaseEntry, EnvStageNPM:
		return true
	}
	return false
}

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
// merge-queue re-verification. Every field is evidence the Server can
// check against its own records; the zero value is never sent. The
// machine identity is the lease's authenticated RunnerID on the transport;
// the Job.Claim is deliberately not duplicated here, because the result is
// archived as JSON.
type EnvMissing struct {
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
// unknown stage, a malformed OID or an unknown platform — stays unproved
// and keeps the conservative handling; it is never repaired by inference.
func (m *EnvMissing) Valid() bool {
	if m == nil {
		return false
	}
	for _, oid := range []string{m.Base, m.Head, m.CandidateBase, m.Synth, m.SynthTree} {
		if !GitOID(oid) {
			return false
		}
	}
	if m.CheckIndex < 0 || len(m.ArgvDigest) != 64 || !isLowerHex(m.ArgvDigest) {
		return false
	}
	if !ValidEnvStage(m.Stage) || !validEnvTool(m.Tool) {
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
