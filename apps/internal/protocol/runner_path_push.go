package protocol

// Issue #1082 wave 1: the backward-compatible custom-path push / retest
// contract riding the existing authenticated heartbeat. This wave pins
// only the wire shapes and their validation; Server-side storage, admin
// routes and the Runner's consume/probe wiring belong to later waves.
//
// Direction and carrier:
//
//   - Uplink (Runner → Server): the Runner declares support and reports
//     retest results as three additive RunnerSnapshot fields. Everything
//     is omitempty: an old Runner omits all of them and keeps working;
//     an old Server ignores them.
//   - Downlink (Server → Runner): the Server MAY attach one
//     ExpectedPathConfig to the heartbeat response. The field is a
//     pointer, so absence is meaningful (old Server, or nothing to
//     change) and a present message is an authoritative full replacement.
//
// Contract invariants this wave pins (later waves must keep them):
//
//   - Explicit support marker. A Runner reports PathsSupport
//     "paths-v1" exactly when it implements this contract. A snapshot
//     without the marker carries no remote results and never counts as
//     one; the Server reads its remote-path capability as unknown, never
//     as satisfied.
//   - Probed revision echo. Every remote result set reports the config
//     Revision it actually probed under. The Server matches a report to
//     its own expected config only when the revision equals its current
//     expected revision; a stale or foreign revision is never accepted
//     as a current result. Each Server save issues a fresh, strictly
//     increasing revision, so two concurrent saves can never make a
//     Runner's report match the wrong config.
//   - Independent remote result list. Remote-path retest results travel
//     in their own list, separate from CustomPaths (the locally
//     preconfigured runner.json declarations). A local declaration index
//     can therefore never be presented as — or confused with — a remote
//     pushed-path result.
//   - Old snapshots never impersonate new results. No support marker ⇒
//     no remote results, full stop; validation refuses a report without
//     the marker so a half-upgraded Runner cannot fabricate coverage.
//   - No paths, no credentials in results. Results reuse PathObservation,
//     whose wire contract already refuses host paths and free-form
//     diagnostics in names, versions and reasons. The configured path
//     itself travels only in the downlink, to the Runner that probes it.
//   - Downlink is an ordered, complete per-kind list. Each kind's
//     entries carry contiguous zero-based indexes, so the Runner probes
//     and reports by (revision, kind, index) without the Server ever
//     seeing the path it correlates. An empty Paths list explicitly
//     removes every pushed path; a nil Paths list inside a present
//     message is refused, so "remove all" and "malformed" never blur.

// PathPushSupportV1 is the uplink support marker: a Runner sets
// RunnerSnapshot.PathsSupport to this value exactly when it implements
// the path push/retest contract of this file.
const PathPushSupportV1 = "paths-v1"

// maxExpectedPathBytes bounds one downlink path. It bounds wire size, not
// filesystem semantics; the Runner's probe still reports path-invalid for
// anything it cannot use.
const maxExpectedPathBytes = 512

// ExpectedPath is one Server-pushed custom path declaration in the
// downlink. Path travels only toward the Runner that probes it; it never
// appears in any uplink result.
type ExpectedPath struct {
	// Kind is PathKindToolchain or PathKindCLI.
	Kind string `json:"kind"`
	// Index is the zero-based position of this entry within the same
	// kind's ordered list. Indexes are contiguous per kind, so the
	// Runner's (kind, index) report correlates back without ambiguity.
	Index int `json:"index"`
	// Path is the host path to add for this kind's probing. It stays on
	// the Runner; results never echo it.
	Path string `json:"path"`
}

// Validate is the exported form of ExpectedPath's wire validation, so the
// Server's storage layer and the Runner's downlink consumer share one
// validation of a configured path.
func (e ExpectedPath) Validate() error { return e.validate() }

func (e ExpectedPath) validate() error {
	if !ValidPathKind(e.Kind) {
		return errCapability("invalid path kind")
	}
	if e.Index < 0 {
		return errCapability("negative path index")
	}
	if e.Path == "" || len(e.Path) > maxExpectedPathBytes {
		return errCapability("invalid path length")
	}
	for _, r := range e.Path {
		if r == '\n' || r == '\r' || (r < 0x20 && r != '\t') {
			return errCapability("control character in path")
		}
	}
	return nil
}

// ExpectedPathConfig is the optional downlink the Server attaches to a
// heartbeat response. A nil field reads as "old Server or nothing to
// change": the Runner keeps its current pushed configuration. A present
// message is authoritative and complete: it replaces the entire pushed
// configuration, and an empty Paths list explicitly removes every pushed
// path (a nil Paths list inside a present message is refused).
type ExpectedPathConfig struct {
	// Revision is the Server-issued configuration revision this message
	// carries. The Runner echoes it back with its retest results, so the
	// Server can tell which configuration a report actually probed.
	// Strictly positive: 0 is reserved for "no pushed configuration".
	Revision int64 `json:"revision"`
	// Paths is the ordered, complete list of pushed paths across both
	// kinds, each kind's entries indexed 0..n-1 in order. An empty list
	// removes all pushed paths.
	Paths []ExpectedPath `json:"paths"`
}

// HeartbeatPathsResponse is the response of the dedicated exec operation
// "heartbeat-paths". The old Server answers the heartbeat-capabilities
// request with DisallowUnknownFields, so the path contract rides its own
// operation instead: the Runner posts its snapshot (with the optional
// RemotePathReport) there, and the answer carries the Server's current
// ExpectedPathConfig when the Runner has not yet reported under that
// revision. An omitted expected_paths field means "no update": the Runner
// keeps its current pushed configuration.
type HeartbeatPathsResponse struct {
	ExpectedPaths *ExpectedPathConfig `json:"expected_paths,omitempty"`
	// CLIReasonSupport declares the Server's supported CLI probe reason
	// vocabulary extension (#1132). Empty means "this Server only knows
	// the pre-#1132 reasons": the Runner must degrade any
	// runtime-missing reason to the conservative sandbox-refused before
	// sending a capability block on any route. The only supported value
	// today is CLIREasonsSupportRuntimeMissing; the heartbeat-paths
	// response is the one negotiated downlink both sides already share,
	// so the support proof rides it instead of a new route or header.
	CLIReasonSupport string `json:"cli_reason_support,omitempty"`
}

// CLIREasonsSupportRuntimeMissing is the Server's downlink support marker:
// a heartbeat-paths response carrying exactly this value proves the
// Server's reason allowlist accepts CLIReasonRuntimeMissing (and the
// whole current fixed vocabulary), so the Runner may report it verbatim.
const CLIREasonsSupportRuntimeMissing = "runtime-missing-v1"

// Validate checks one downlink message's structure, including the reason
// support marker: an unknown marker is a Server-side defect the Runner
// must treat as "support not proven", never as proven.
func (c *HeartbeatPathsResponse) Validate() error {
	if c == nil {
		return errCapability("nil heartbeat paths response")
	}
	switch c.CLIReasonSupport {
	case "", CLIREasonsSupportRuntimeMissing:
	default:
		return errCapability("unknown cli reason support marker")
	}
	if c.ExpectedPaths != nil {
		return c.ExpectedPaths.Validate()
	}
	return nil
}

// Validate checks one downlink message's structure.
func (c *ExpectedPathConfig) Validate() error {
	if c == nil {
		return errCapability("nil expected path config")
	}
	if c.Revision < 1 {
		return errCapability("expected path config revision must be positive")
	}
	if c.Paths == nil {
		return errCapability("nil paths must be omitted, not sent")
	}
	// Per kind: entries must arrive in ascending order with contiguous
	// zero-based indexes, so the list's order is itself the correlation
	// contract.
	counts := make(map[string]int)
	for _, e := range c.Paths {
		if err := e.validate(); err != nil {
			return err
		}
		if e.Index != counts[e.Kind] {
			return errCapability("non-contiguous path index")
		}
		counts[e.Kind]++
	}
	return nil
}

// RemotePathReport is one uplink retest result set: the configuration
// revision the Runner actually probed under, and the observations for the
// pushed paths of that revision. It is deliberately a separate list from
// RunnerCapabilities.CustomPaths (local runner.json declarations), so a
// local index can never masquerade as a remote result.
type RemotePathReport struct {
	// Revision is the revision of the pushed configuration these results
	// were probed under. 0 is valid only with an empty Results list: it
	// reads as "nothing was pushed, nothing to probe".
	Revision int64 `json:"revision"`
	// Results holds one observation per pushed path of this revision,
	// keyed by (kind, index). A present report carries a non-nil list;
	// an empty list with revision 0 reads as "no pushed paths".
	Results []PathObservation `json:"results"`
}

// Validate checks one report's structure, reusing PathObservation's wire
// contract so a result can never carry the path itself or credentials.
func (r *RemotePathReport) Validate() error {
	if r == nil {
		return errCapability("nil remote path report")
	}
	if r.Revision < 0 {
		return errCapability("negative remote path revision")
	}
	if r.Revision == 0 && len(r.Results) > 0 {
		return errCapability("results without a configuration revision")
	}
	if r.Results == nil {
		return errCapability("nil results must be omitted, not sent")
	}
	seen := make(map[pathObservationKey]bool, len(r.Results))
	for _, o := range r.Results {
		key := pathObservationKey{kind: o.Kind, index: o.Index}
		if seen[key] {
			return errCapability("duplicate remote path observation")
		}
		seen[key] = true
		if err := o.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate is the exported form of PathObservation's wire validation, so
// cross-wave consumers (heartbeat wiring, Server storage and the Runner's
// probe loop) share one validation without re-implementing the
// state/reason rules.
func (o PathObservation) Validate() error { return o.validate() }

// ValidatePathPush checks the additive path-push fields of one heartbeat
// snapshot: the support marker, and the remote report when present. A
// snapshot that reports results without declaring support is refused, so
// an old or half-upgraded Runner can never impersonate a new result.
func (s RunnerSnapshot) ValidatePathPush() error {
	switch s.PathsSupport {
	case "":
		if s.RemotePaths != nil {
			return errCapability("remote path report without support marker")
		}
		return nil
	case PathPushSupportV1:
		if s.RemotePaths != nil {
			return s.RemotePaths.Validate()
		}
		// Support declared with no report yet (nothing pushed, or the first
		// probe pass has not completed) is valid and reads as unknown.
		return nil
	default:
		return errCapability("unknown path push support marker")
	}
}

// CurrentRemotePaths answers whether one heartbeat snapshot may count as a
// current retest result for the Server's expected revision, and returns
// the matching observations when it may. This is the one shared matcher
// behind the revision-echo invariant: a snapshot without the support
// marker, without a report, or probed under any revision other than
// expectedRevision reads as unknown — never as a result. Later waves'
// Server storage must match reports through this function so concurrent
// saves and stale Runner snapshots can never cross-correlate.
func CurrentRemotePaths(snap RunnerSnapshot, expectedRevision int64) []PathObservation {
	if snap.PathsSupport != PathPushSupportV1 || snap.RemotePaths == nil {
		return nil
	}
	if snap.RemotePaths.Revision != expectedRevision {
		return nil
	}
	return snap.RemotePaths.Results
}
