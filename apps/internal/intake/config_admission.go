package intake

// Startup admission for the Intake model command (#998). Intake reuses one
// native CLI session through the CLI's explicit resume contract, so only
// Codex (`codex exec ...`), Claude Code (`claude ...`) and Pi (`pi ...`)
// qualify; the same recognition the session lifecycle and the per-call
// capture use decides admission, without a second concept. Unsupported
// commands are rejected here — before the Intake serves any round — with a
// clear bounded error instead of failing every round later.

import (
	"errors"
	"fmt"
	"strings"
)

// ValidateModelCommand reports whether the configured model command has a
// supported explicit session-resume contract. The argument is the raw
// `model` array from the Intake configuration; it is never mutated.
func ValidateModelCommand(argv []string) error {
	cli := nativeCLIFor(argv)
	switch cli {
	case intakeNativeClaude, intakeNativePi:
	case intakeNativeCodex:
		if len(argv) < 2 || argv[1] != "exec" {
			return errors.New(`model 命令是 codex 但缺少 exec 子命令（须为 "codex exec ..."），无显式会话恢复契约`)
		}
	default:
		return errors.New("model 命令必须是支持显式会话恢复的 codex、claude 或 pi；其他 CLI 不能作为 Intake 使用")
	}
	return rejectConfiguredSessionSelectors(cli, argv)
}

// sessionSelectorFlags lists the configured flags of each supported CLI that
// would select or guess a native session (`--continue`, `--last`, an
// explicit `--resume <id>` and friends). The session lifecycle injects the
// conversation's own explicit session identity every round, so a configured
// selector would either conflict with it or bypass conversation isolation by
// guessing session ownership. Such commands are rejected at admission time;
// normal documented argv keeps working.
var sessionSelectorFlags = map[string]map[string]bool{
	intakeNativeCodex: {
		"--last": true,
	},
	intakeNativeClaude: {
		"--resume": true, "-r": true,
		"--continue": true, "-c": true,
		"--fork-session": true, "--session-id": true,
	},
	intakeNativePi: {
		"--resume": true, "-r": true,
		"--continue": true, "-c": true,
		"--session-id": true, "--fork": true,
		// Pi's `--session <path|id>` and `--session-dir <dir>` (split and
		// equals forms) open or redirect a specific session store directly,
		// conflicting with the lifecycle-injected explicit session identity.
		"--session": true, "--session-dir": true,
		// Pi's `--agent-dir` outranks the app-controlled `PI_CODING_AGENT_DIR`
		// environment variable, so a configured value would move Pi's config,
		// credentials and default session store outside the app-managed private
		// directory. Rejected in both split and equals forms.
		"--agent-dir": true,
	},
}

// rejectConfiguredSessionSelectors rejects a configured argv that carries a
// session selector. Flags after a bare `--` are positional prompt text and
// are not examined, matching the runtime sanitization convention. The Codex
// `resume` subcommand is rejected wherever it appears before `--`, because
// options may precede it (`codex exec --sandbox read-only resume <id>`).
func rejectConfiguredSessionSelectors(cli string, argv []string) error {
	flags := sessionSelectorFlags[cli]
	for i := 1; i < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if cli == intakeNativeCodex && argv[i] == "resume" {
			return errors.New(`model 命令包含 "codex exec resume ..."：Intake 由系统显式注入会话标识，禁止配置会话选择子命令`)
		}
		name := strings.SplitN(argv[i], "=", 2)[0]
		if flags[name] {
			return fmt.Errorf("model 命令包含会话选择参数 %q：Intake 由系统显式注入会话标识，禁止配置猜测性会话选择器", name)
		}
	}
	return nil
}
