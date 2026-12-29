package node

// Issue #1064: the Runner's default, real-time, side-effect-free capability
// probe. Every reported fact comes from a bounded observation of this
// Runner's actual model identity state; nothing here launches a CLI, calls
// a network service, writes any file, or infers availability from history.
//
// What counts as logged in: an OAuth login whose token is present AND not
// expired in the identity file the real CLI itself uses. CLI installation,
// configuration presence and raw key existence are never login: an
// API-key-only document, an unreadable or malformed identity file, and a
// probe that could not conclude all report unknown with the fixed
// probe-failed reason; an expired OAuth token reports unavailable.
//
// Probe boundary (recorded for review): this build observes the host
// identity files of the codex and claude CLIs (the same entries the Runner's
// model launches link, #1015) and no others. Zhipu's own login rides those
// identity files per model and has no independent observer here, so it is
// omitted from the report (absent = unknown, never ready). The Intake entry
// is hosted by the Server process and cannot be attributed to this Runner
// from inside the node, so Intake always reports unknown with the fixed
// probe-unsupported reason — never the global Intake channel and never a
// binary check.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// capabilityProbeTimeout bounds one whole probe pass. The probe reads a few
// small local files only, so the bound exists to keep a pathological
// filesystem from stalling the heartbeat loop, and a timeout degrades the
// affected observation to unknown with probe-failed, never to a guess.
const capabilityProbeTimeout = 2 * time.Second

// capabilityFileMaxBytes bounds one identity file read; real auth documents
// stay far below this (the team's own codex guard uses 1 MiB).
const capabilityFileMaxBytes = 1 << 20

// probeCapabilities observes this Runner's capability state once. It never
// returns nil: a wholly failed pass still yields a valid block whose
// observations degrade to unknown with their fixed reasons.
func probeCapabilities(ctx context.Context) *p.RunnerCapabilities {
	caps := probeBaseCapabilities(ctx)
	caps.Entries = []p.EntryCapability{probeVerifyEntryStateEntry(ctx)}
	return caps
}

// probeBaseCapabilities observes everything without the entry probe.
func probeBaseCapabilities(ctx context.Context) *p.RunnerCapabilities {
	ctx, cancel := context.WithTimeout(ctx, capabilityProbeTimeout)
	defer cancel()
	caps := &p.RunnerCapabilities{}
	if plat, ok := p.ParseRunnerPlatform(p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}.String()); ok {
		caps.Platform = &plat
	}
	caps.ModelLogins = []p.ModelLoginCapability{
		probeLogin(ctx, "CODEX_HOME", ".codex", "auth.json", codexLoginState),
		probeLogin(ctx, "CLAUDE_CONFIG_DIR", ".claude", ".credentials.json", claudeLoginState),
	}
	caps.Intake = &p.IntakeCapability{State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported}
	return caps
}

// probeVerifyEntryStateEntry is the uncached wrapper for tests.
func probeVerifyEntryStateEntry(ctx context.Context) p.EntryCapability {
	state, reason := probeVerifyEntryState(ctx)
	return p.EntryCapability{ID: "platform-verify", State: state, Reason: reason}
}

// probeCapabilitiesCached is the heartbeat path: base observations fresh
// every beat, the platform-verify entry memoized per TTL.
func (c *Client) probeCapabilitiesCached(ctx context.Context) *p.RunnerCapabilities {
	caps := probeBaseCapabilities(ctx)
	caps.Entries = []p.EntryCapability{c.verifyEntryCapability(ctx)}
	return caps
}

// loginState is one observation's conclusion.
type loginState int

const (
	loginReady loginState = iota
	loginUnavailable
	loginUnknown
)

// probeLogin observes one model identity: the CLI's own host identity file,
// resolved exactly like the launch path resolves it (explicit env override
// or the default under the user's home). Any read or parse failure, and any
// timeout, reports unknown with the fixed probe-failed reason.
func probeLogin(ctx context.Context, envVar, defaultDir, file string, observe func([]byte, time.Time) loginState) p.ModelLoginCapability {
	failed := p.ModelLoginCapability{ID: providerForCLI(defaultDir), State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}
	done := make(chan p.ModelLoginCapability, 1)
	go func() {
		done <- observeLogin(envVar, defaultDir, file, observe)
	}()
	select {
	case r := <-done:
		return r
	case <-ctx.Done():
		return failed
	}
}

func observeLogin(envVar, defaultDir, file string, observe func([]byte, time.Time) loginState) p.ModelLoginCapability {
	failed := p.ModelLoginCapability{ID: providerForCLI(defaultDir), State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}
	dir := os.Getenv(envVar)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return failed
		}
		dir = filepath.Join(home, defaultDir)
	}
	raw, err := readFileBounded(filepath.Join(dir, file), capabilityFileMaxBytes)
	if err != nil {
		return failed
	}
	switch observe(raw, time.Now()) {
	case loginReady:
		failed.State, failed.Reason = p.CapabilityReady, ""
	case loginUnavailable:
		// Confirmed unavailable is allowed an empty reason by contract.
		failed.State, failed.Reason = p.CapabilityUnavailable, ""
	}
	return failed
}

// readFileBounded refuses directories and oversized documents, reading the
// identity file the Runner's own user can already read.
func readFileBounded(path string, limit int64) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, os.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

// providerForCLI maps the observed identity directory to the trusted public
// provider ID the wire knows. Unknown directories never produce a report.
func providerForCLI(defaultDir string) string {
	switch defaultDir {
	case ".codex":
		return "openai"
	case ".claude":
		return "anthropic"
	default:
		return ""
	}
}

// codexLoginState reads the codex auth document the way the team's own auth
// path does: OAuth login only counts when the access token decodes and its
// exp claim is still in the future. An expired token is a confirmed
// unavailable; an API-key-only or undecodable document stays unknown — key
// existence is not login.
func codexLoginState(raw []byte, now time.Time) loginState {
	var doc struct {
		Tokens *struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Tokens == nil || doc.Tokens.AccessToken == "" {
		return loginUnknown
	}
	exp, ok := jwtExpiry(doc.Tokens.AccessToken)
	if !ok {
		return loginUnknown
	}
	if now.Before(exp) {
		return loginReady
	}
	return loginUnavailable
}

// claudeLoginState reads the claude OAuth credential document: ready only
// while the recorded OAuth expiry is still in the future. An expired record
// is confirmed unavailable; anything unreadable stays unknown.
func claudeLoginState(raw []byte, now time.Time) loginState {
	var doc struct {
		OAuth *struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.OAuth == nil || doc.OAuth.AccessToken == "" {
		return loginUnknown
	}
	if doc.OAuth.ExpiresAt <= 0 {
		return loginUnknown
	}
	if now.Before(time.UnixMilli(doc.OAuth.ExpiresAt)) {
		return loginReady
	}
	return loginUnavailable
}

// jwtExpiry decodes one JWT payload's exp claim. The signature is not
// verified here: the probe reads the file the CLI itself wrote and trusts
// the CLI's own issuance, and it performs no network call — this is a
// local login-state observation, not an authentication decision.
func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}
