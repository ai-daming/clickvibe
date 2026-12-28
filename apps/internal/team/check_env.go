package team

// Project-check credential isolation (#642, #1015): the check subprocess
// starts from the shared allowlisted base environment (procBaseEnv), which
// inherits only the closed list of locale, terminal, TLS-trust, proxy and
// Windows OS-discovery entries by name — never a credential, a personal
// directory or a toolchain configuration. Task-specific entries (managed
// HOME/TMPDIR, authorized caches) are appended by the caller, and model CLI
// credentials never enter: checks never need them, and their archived output
// must not carry them.

import (
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// checkCredentialEnv reports whether an environment variable name carries a
// credential or authentication entry point a managed process must not
// inherit. The single authoritative answer lives in procenv.CredentialEntry;
// this wrapper keeps the existing team-local call sites (fsbox read grants,
// archive redaction) on one behavior.
//
// The covered names are the Runner's own credentials, the Feishu/GitHub/SSH
// prefixes, the Git authentication entry points and arbitrary git config,
// the CLI state directories, and provider API keys, tokens, secrets,
// passwords and credentials. Ordinary build, proxy and locale variables are
// not credentials; GIT_CONFIG_NOSYSTEM, GIT_TERMINAL_PROMPT, GIT_EDITOR and
// GIT_PAGER stay, and git keeps its authorized host configuration through
// the trusted-command boundary.
func checkCredentialEnv(key string) bool {
	return procenv.CredentialEntry(key)
}

// checkBaseEnv is the allowlisted base environment a check subprocess starts
// from (the shared procBaseEnv). The caller composes the complete check
// environment as append(checkBaseEnv(), env...) — env already carrying the
// check identity's managed HOME, TMPDIR, artifacts and authorized caches —
// and hands it to the unified sandbox boundary in one piece, so the
// isolation wrapper never rebuilds an environment from unfiltered ambient
// values that could carry a credential back in (#906 E).
func checkBaseEnv() []string {
	return procBaseEnv()
}
