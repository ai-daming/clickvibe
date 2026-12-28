package server

import (
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Dispatch-time platform matching (issue #1022, design §6): before the
// Server signs a new lease — an ordinary claim on its selected baseline, a
// queue re-verification on the baseline it will synthesize onto — only the
// proved hard platform conditions of that exact baseline are matched
// against the request's declared platform. Version pins, lock-file facts,
// unproven script conditions and every other unknown never block: they are
// not conditions a machine can prove or refute at claim time. A request
// without a valid declaration (an older Runner) reads as undeclared — an
// undeclared machine is never a satisfied mandatory condition, so mixed
// old/new fleets cannot bypass a proved requirement. Every judgment is
// request-local: the next claim re-derives the facts from the then-current
// baseline and re-reads the declaration, so a new machine or a changed
// baseline re-matches without any stored or heartbeat state.

// osAliases maps a declared Go GOOS onto the Node engines.os tokens it
// satisfies. windows and win32 name the same platform; every other value
// matches by identity, and an unknown token satisfies nothing.
func osAliases(goos string) []string {
	if goos == "windows" {
		return []string{"windows", "win32"}
	}
	return []string{goos}
}

// cpuAliases maps a declared Go GOARCH onto the Node engines.cpu tokens it
// satisfies: x64/amd64 and the 386/ia32, mipsle/mipsel renames; every
// other value matches by identity.
func cpuAliases(goarch string) []string {
	switch goarch {
	case "amd64":
		return []string{"amd64", "x64"}
	case "386":
		return []string{"386", "ia32"}
	case "mipsle":
		return []string{"mipsle", "mipsel"}
	default:
		return []string{goarch}
	}
}

// platformDims splits one proved hard platform constraint into its
// dimension, whether it is an exclusion list, and the alternative tokens
// it allows. Only the resolver's "os=…", "os!=…", "cpu=…", "cpu!=…"
// shapes participate; anything else is not a machine-checkable condition.
func platformDims(f checkenv.Fact) (dim string, excl bool, set []string, ok bool) {
	if f.Kind != checkenv.FactHard || f.Tool != "platform" {
		return "", false, nil, false
	}
	for _, d := range []string{"os", "cpu"} {
		rest, found := strings.CutPrefix(f.Constraint, d+"!=")
		if found {
			return d, true, strings.Split(rest, "|"), true
		}
		rest, found = strings.CutPrefix(f.Constraint, d+"=")
		if found {
			return d, false, strings.Split(rest, "|"), true
		}
	}
	return "", false, nil, false
}

// factCondition renders one fact with its origins for the blocked-issue
// diagnostic: the check entry and the declaring file stay locatable.
func factCondition(f checkenv.Fact) string {
	c := f.Constraint
	if f.Origin.File != "" {
		c += " file=" + f.Origin.File
	}
	if f.Origin.Entry >= 0 {
		c += fmt.Sprintf(" entry=%d", f.Origin.Entry)
	}
	return c
}

// platformDispatchBlock matches one baseline's proved hard platform facts
// against the request's declared platform and returns a bounded redacted
// blocked-issue reason, or "" when the dispatch may proceed. Every proved
// condition — inclusion or exclusion — requires the corresponding platform
// declaration: an undeclared request blocks whenever any proved condition
// exists, and its reason says so — 机器未声明, not 不匹配. At most three
// conditions are named so the reason stays one bounded line.
func platformDispatchBlock(snap checkenv.Snapshot, plat p.RunnerPlatform, declared bool) string {
	var conds []string
	for _, f := range snap.Facts {
		dim, excl, set, ok := platformDims(f)
		if !ok {
			continue
		}
		if !declared {
			// No declaration can prove inclusion or exclusion satisfied.
			conds = append(conds, factCondition(f))
			if len(conds) == 3 {
				break
			}
			continue
		}
		aliases := osAliases(plat.GOOS)
		if dim == "cpu" {
			aliases = cpuAliases(plat.GOARCH)
		}
		hit := false
		for _, a := range aliases {
			for _, v := range set {
				if a == v {
					hit = true
				}
			}
		}
		// An exclusion list blocks when the machine hits it; an inclusion
		// list blocks when the machine misses every alternative.
		if hit == excl {
			conds = append(conds, factCondition(f))
			if len(conds) == 3 {
				break
			}
		}
	}
	if len(conds) == 0 {
		return ""
	}
	head := fmt.Sprintf("机器平台 %s/%s 不满足", plat.GOOS, plat.GOARCH)
	if !declared {
		head = "机器未声明平台，无法确认满足"
	}
	return p.Diagnostic("本次派发被环境条件阻止（" + head + " " +
		strings.Join(conds, "; ") + "）；候选保留原位，下次领取请求将重新判断。")
}

// errPlatformBlocked marks a refused dispatch whose only cause is a
// proved platform condition no available machine satisfies. Like a
// dependency block it counts no failure and arms no backoff: the issue
// keeps its position and the next claim request re-judges.
func errPlatformBlocked(reason string) error {
	return &blockedErr{err: fmt.Errorf("%w: %s", errBlocked, reason)}
}
