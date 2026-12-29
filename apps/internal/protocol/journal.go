package protocol

import "github.com/ai-daming/clickvibe/apps/internal/usage"

// Per-launch journal: the durable, replay-safe record of one actual CLI
// launch inside a Team run. The Team spools the launch's raw streams,
// original prompt, final text and native session evidence into a
// claim-local directory under JournalRoot, hands every captured file to
// the issue's permanent original store as digest-bound original events,
// and only then removes the spool. The names here are the shared contract
// between the Team (writer), the Runner's sweep (cleanup guard) and the
// Server (readers), so no side invents its own convention.
const (
	// JournalRoot is the top-level directory of the per-launch journal
	// spool inside a claim (team) directory. Its presence with an
	// unarchived launch keeps the whole claim alive: the sweep never
	// deletes native evidence before its handoff is confirmed.
	JournalRoot = "journal"

	// JournalOpenName marks a spool directory whose launch has not yet
	// produced its complete record. Its removal means the record is
	// complete — whether or not the handoff has succeeded yet.
	JournalOpenName = "open"

	// JournalMetaName is the launch's bounded metadata: identity, timing,
	// outcome, captured files and explicitly recorded gaps. It is itself
	// streamed into the original store during the handoff. The large
	// bodies (prompt, raw streams, final text) live in their own spool
	// files, never inside the metadata.
	JournalMetaName = "meta.json"

	// JournalLedgerName records which spool files this launch already
	// handed off, with the digest each original event carried, so a
	// resumption or resend re-logs nothing (replay-safe identities).
	JournalLedgerName = "handoff.json"

	// JournalArchivedName marks a spool directory whose handoff reached
	// its end state: either confirmed into the original store, or
	// honestly impossible (no artifact store — the summary event says
	// so). Only its presence lets the sweep reclaim the claim.
	JournalArchivedName = "archived.json"

	// JournalKind is the event kind of the per-launch summary. It carries
	// the launch identity, the observable launch facts (CLI, model label,
	// timing, outcome, end cause) and the original paths of the streamed
	// record and native files — never raw chat, credentials or prompts.
	JournalKind = "journal"
)

// JournalEntry is one file a launch spooled: the relative name inside its
// spool directory, the SHA-256 digest of exactly those bytes and the byte
// count. Digests let every reader check the handoff and let a replay
// recognize already-archived bytes.
type JournalEntry struct {
	Rel    string `json:"rel"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// JournalLedger is the replay guard of one launch's handoff: every entry
// already handed off, with the digest its standing original event is bound
// to. A resumed handoff skips exactly these.
type JournalLedger struct {
	Version int            `json:"version"` // 1
	Entries []JournalEntry `json:"entries"`
}

// JournalSummary is the bounded, secret-free summary of one CLI launch —
// the body of the JournalKind event. It answers, for one actual launch,
// which identity it ran under, what native evidence exists, when it ran
// and how it ended. It never duplicates model bodies: those live in the
// originals the Files entries name.
type JournalSummary struct {
	Version int `json:"version"` // 1
	// Kind names the producer that spooled the record: empty for an
	// actual CLI launch, or one of the shared evidence producer kinds
	// ("lifecycle", "message", "tool", "check", "scene"). Recovery is
	// producer-agnostic: every spool under the journal root settles or
	// salvages the same way, and the kind scopes the spool directory and
	// the deterministic event IDs.
	Kind         string         `json:"kind,omitempty"`
	Session      string         `json:"session,omitempty"`
	Member       string         `json:"member,omitempty"`
	Role         string         `json:"role,omitempty"`
	Delegation   int            `json:"delegation,omitempty"`
	Launch       int            `json:"launch,omitempty"`
	Attempt      int            `json:"attempt,omitempty"`
	Instance     string         `json:"instance,omitempty"` // the run instance that owned the launch; a resumption of the same claim mints its own, so its launches never reuse a dead run's identities
	CLI          string         `json:"cli,omitempty"`
	Model        string         `json:"model,omitempty"`
	ArgvKey      string         `json:"argv_key,omitempty"`
	NativeSource string         `json:"native_source,omitempty"` // the CLI's private state dir, recorded before exec so recovery can salvage from a surviving source; local recovery metadata only — the outbound JournalKind event never carries it (see durableJournal.outbound)
	StartedAt    string         `json:"started_at,omitempty"`
	EndedAt      string         `json:"ended_at,omitempty"`
	Outcome      string         `json:"outcome,omitempty"` // ok, failover, timeout, watchdog, error, cancelled, interrupted (recovery of a killed launch)
	Cause        string         `json:"cause,omitempty"`   // bounded, redacted end cause
	Files        []JournalEntry `json:"files,omitempty"`
	Gaps         []string       `json:"gaps,omitempty"` // explicitly recorded gaps, never guessed
	// Tools records the managed Go/Node toolchain facts the launch's shared
	// preparation selected (#1021), additive and secret-safe: family, target
	// version, host/managed source and the probed actual versions. Paths,
	// environment values and credentials are never recorded here.
	Tools []LaunchTool `json:"tools,omitempty"`
}

// LaunchTool is one selected managed tool fact of one CLI launch. Source is
// "host" (compatible host binary reused) or "managed" (provisioned
// release); Actual and NPM are the probed actual versions, absent when
// they could not be verified.
type LaunchTool struct {
	Tool    string `json:"tool"`
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"`
	Actual  string `json:"actual,omitempty"`
	NPM     string `json:"npm,omitempty"`
}

// JournalUsageName is the per-launch usage record's spool relative name
// (#645): one actual launch's per-request usage facts and bounded counts,
// archived like any other journal original and cited by the launch's
// JournalSummary Files entry. The Server reads it back by digest through
// the same original store as every other journal file.
const JournalUsageName = "usage.json"

type JournalUsageCounts struct {
	Requests int `json:"requests"`
	Reported int `json:"reported,omitempty"`
	TrueZero int `json:"true_zero,omitempty"`
	// Missing counts requests whose usage was never reported. It is
	// provable only when the launch knows how many requests it made.
	Missing int `json:"missing,omitempty"`
}

// JournalUsageLaunch identifies the launch a usage.json belongs to. It
// mirrors the dispatch identity the JournalSummary and deterministic
// event IDs derive from, so two launches with identical facts — for
// example two launches that observed no requests at all — still archive
// distinct usage bytes instead of colliding on one content digest.
type JournalUsageLaunch struct {
	Session    string `json:"session,omitempty"`
	Member     string `json:"member,omitempty"`
	Delegation int    `json:"delegation,omitempty"`
	Launch     int    `json:"launch,omitempty"`
	Attempt    int    `json:"attempt,omitempty"`
	Instance   string `json:"instance,omitempty"`
}

// JournalUsage is the content of one launch's usage.json: every per-request
// usage.Fact the launch could anchor to its native evidence, plus the
// bounded count of requests that ran without a verifiable usage record —
// missing stays a count, never a fabricated zero. The structure mirrors
// the Team writer's actual usage.json body (internal/team/usage_facts.go):
// facts at the top level, the launch identity and the bounded counts under
// counts. Re-archiving the same launch carries the same facts and identity,
// so the Server-side usage.Merge by request key keeps resends and
// retransmissions from double counting.
type JournalUsage struct {
	// Version is reserved for the journal envelope's versioning; the Team
	// spool writer omits it, so an absent field (0) means the current
	// structure. Readers must not require it.
	Version int                 `json:"version,omitempty"`
	Launch  *JournalUsageLaunch `json:"launch,omitempty"`
	Facts   []usage.Fact        `json:"facts,omitempty"`
	Counts  JournalUsageCounts  `json:"counts"`
}
