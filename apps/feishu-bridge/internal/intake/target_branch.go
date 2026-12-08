package intake

import (
	"regexp"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	targetBranchHeading    = "【目标分支】"
	targetBranchCorrection = "请需求提出人发送 /base-branch <分支名> 修正目标，或发送 /base-branch --default 使用仓库默认分支。"
)

var targetBranchDirective = regexp.MustCompile(`^(?:/base-branch(?:[ \t]+|$)|目标分支[ \t]*[:：][ \t]*|请将目标分支设为[ \t]*)(.*)$`)
var targetBranchName = regexp.MustCompile(`^[a-zA-Z0-9_./-]{1,255}$`)

// An explicit declaration occupies the first line of a requester text message.
// Additional lines can describe the request.
func parseTargetBranch(text string) (branch string, selected, malformed bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	match := targetBranchDirective.FindStringSubmatch(strings.TrimSpace(line))
	if match == nil {
		return "", false, false
	}
	branch = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(match[1]), "。"))
	switch branch {
	case "--default", "默认":
		return "", true, false
	}
	return branch, true, !targetBranchName.MatchString(branch)
}

func activeTargetBranch(rows []store.Message, requester, routeDefault string) (override string, malformed bool) {
	if requester == "" {
		return "", false
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if row.Role != RoleUser || row.SenderOpenID != requester || !row.TargetBranchSelection {
			continue
		}
		branch, selected, invalid := parseTargetBranch(row.Text)
		if !selected || invalid {
			return "", true
		}
		if branch == routeDefault {
			return "", false
		}
		return branch, false
	}
	return "", false
}

func targetBranchScopePrefix(branch string) string {
	if branch == "" {
		return ""
	}
	return targetBranchHeading + branch + "\n"
}

// Keep the confirmed target heading reserved for the server.
func scopeProse(text string) string {
	var lines []string
	for line := range strings.SplitSeq(SanitizeSecretsKeepLinks(text), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), targetBranchHeading) {
			lines = append(lines, line)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
