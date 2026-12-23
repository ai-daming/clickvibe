package connector

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const approvalPathPreview = 4

// Match local absolute paths, including quoted paths with spaces, while
// keeping slash-separated repository names intact.
const approvalRootedPath = `(?:[A-Z]:[/\\]|~?[/\\])`

var approvalQuotedPath = regexp.MustCompile(`(?i)"` + approvalRootedPath + `[^"\r\n]*"|'` + approvalRootedPath + `[^'\r\n]*'|\x60` + approvalRootedPath + `[^\x60\r\n]*\x60`)
var approvalLocalPath = regexp.MustCompile(`(?i)(^|[^\pL\pN._~/\\<-])` + approvalRootedPath + `[^\s"'\x60<>，。；、）)]+`)
var approvalAbsolutePath = regexp.MustCompile(`(?i)^` + approvalRootedPath)

func (h *feishuHub) approvalCardDetails(item protocol.Item) []any {
	secrets := h.cardDisplaySecrets()
	a := item.Approval
	if a == nil {
		a = &protocol.ApprovalContext{}
	}
	text := func(s string, n int, fallback string) string {
		s = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return ' '
			}
			return r
		}, s)
		if s = obs.Safe(s, secrets...); s == "" {
			return fallback
		}
		return clipRunes(s, n)
	}
	summary := func(s string, n int, fallback string) string {
		s = approvalQuotedPath.ReplaceAllString(s, "[redacted]")
		s = approvalLocalPath.ReplaceAllString(s, "${1}[redacted]")
		return text(s, n, fallback)
	}

	lines := []string{"审批原因：" + summary(a.Reason, 140, "暂无记录")}
	if reason := summary(a.ReapprovalReason, 140, ""); reason != "" {
		lines = append(lines, "再次审批："+reason)
	}
	if n := min(len(a.ProtectedPaths), approvalPathPreview); n > 0 {
		paths := make([]string, 0, n+1)
		for _, path := range a.ProtectedPaths[:n] {
			if approvalAbsolutePath.MatchString(strings.TrimSpace(path)) {
				path = "[redacted]"
			}
			paths = append(paths, text(path, 96, "路径不可用"))
		}
		if n < len(a.ProtectedPaths) {
			paths = append(paths, fmt.Sprintf("…另 %d 项", len(a.ProtectedPaths)-n))
		}
		lines = append(lines, "受保护路径："+strings.Join(paths, "、"))
	}
	stats := "统计暂不可用"
	if s := a.Stats; s != nil {
		stats = fmt.Sprintf("%d 个文件，+%d / -%d", s.Files, s.Additions, s.Deletions)
	}
	ci := "通过"
	if a.CIStatus != "passed" {
		ci = summary(a.CIStatus, 64, "暂无状态")
	}
	review := strings.TrimSpace(a.ReviewSummary)
	if end := strings.IndexAny(review, "\r\n"); end >= 0 {
		review = review[:end]
	}
	lines = append(lines,
		"改动："+stats,
		"交付："+summary(a.DeliverySummary, 200, "暂无摘要"),
		"审查："+summary(review, 140, "暂无摘要"),
		"托管 CI："+ci,
	)
	elements := []any{map[string]any{
		"tag": "div", "text": map[string]string{"tag": "plain_text", "content": strings.Join(lines, "\n")},
	}}
	if link := cardPRLink(item.PR.URL, secrets); link != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": "[查看 PR](" + link + ")"})
	}
	return elements
}

func (h *feishuHub) cardDisplaySecrets() []string {
	if h.eng == nil {
		return h.secrets
	}
	return append(append([]string(nil), h.secrets...), h.eng.secrets...)
}
