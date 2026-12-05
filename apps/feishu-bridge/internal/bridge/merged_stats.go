package bridge

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

const mergedStatsLineBudget = 600

const (
	mergedLeadIcon   = "🧑‍✈️"
	mergedWorkerIcon = "🛠️"
	mergedReviewIcon = "🔍"
)

type mergedRoleStats struct {
	rounds int
	ms     int64
	models map[string]mergedTokenUsage
}

type mergedTokenUsage struct {
	in, out int64
}

func (s *Service) summarizeMergedStats(task daemonclient.Task, runs []daemonclient.TaskRun) (timing, tokens string) {
	roles := make(map[string]*mergedRoleStats)
	workers := make(map[string]struct{})
	anonymousWorkers, failures := 0, 0
	var executionMS int64
	for _, run := range runs {
		ms := mergedRunDurationMS(run)
		executionMS = addMergedCount(executionMS, ms)
		role := strings.TrimSpace(run.Role)
		if role == "review" {
			role = "reviewer"
		}
		stats := roles[role]
		if stats == nil {
			stats = &mergedRoleStats{models: make(map[string]mergedTokenUsage)}
			roles[role] = stats
		}
		stats.rounds++
		stats.ms = addMergedCount(stats.ms, ms)
		if role == "worker" {
			if actor := strings.TrimSpace(run.ActorID); actor != "" {
				workers[actor] = struct{}{}
			} else {
				anonymousWorkers++
			}
		}
		switch run.Status {
		// Wire run_history maps aborted Worker turns to "stopped".
		case "failed", "aborted", "interrupted", "stopped":
			failures++
		}
		if run.TokensIn > 0 || run.TokensOut > 0 {
			model := strings.TrimSpace(run.Model)
			if model == "" || strings.EqualFold(model, "default") {
				model = strings.TrimSpace(run.Backend)
			}
			usage := stats.models[model]
			usage.in = addMergedCount(usage.in, max(0, run.TokensIn))
			usage.out = addMergedCount(usage.out, max(0, run.TokensOut))
			stats.models[model] = usage
		}
	}

	var times []string
	wallMS := mergedWallMS(task)
	switch {
	case wallMS > 0 && executionMS > 0:
		times = append(times, fmt.Sprintf("⏱️ 总耗时 %s（实际执行 %s）", mergedFormatDuration(wallMS), mergedFormatDuration(executionMS)))
	case wallMS > 0:
		times = append(times, "⏱️ 总耗时 "+mergedFormatDuration(wallMS))
	case executionMS > 0:
		times = append(times, "⏱️ 实际执行 "+mergedFormatDuration(executionMS))
	}
	if lead := roles["lead"]; lead != nil {
		times = append(times, fmt.Sprintf("%s Lead %d 轮%s", mergedLeadIcon, lead.rounds, mergedDurationSuffix(lead.ms)))
	}
	if worker := roles["worker"]; worker != nil {
		times = append(times, fmt.Sprintf("%s %d Worker / %d 轮%s", mergedWorkerIcon, len(workers)+anonymousWorkers, worker.rounds, mergedDurationSuffix(worker.ms)))
	}
	if review := roles["reviewer"]; review != nil {
		times = append(times, fmt.Sprintf("%s Review %d 轮%s", mergedReviewIcon, review.rounds, mergedDurationSuffix(review.ms)))
	}
	if failures > 0 {
		times = append(times, fmt.Sprintf("⚠️ 失败重试 %d 次", failures))
	}
	return strings.Join(times, " · "), s.mergedTokenLine(roles)
}

func (s *Service) mergedTokenLine(roles map[string]*mergedRoleStats) string {
	roleOrder := []string{"lead", "worker", "reviewer", "merge"}
	roleLabels := []string{mergedLeadIcon + " Lead", mergedWorkerIcon + " Worker", mergedReviewIcon + " Review", "Merge"}
	ordered := make([]string, 0, len(roles))
	for role := range roles {
		ordered = append(ordered, role)
	}
	rank := func(role string) int {
		if i := slices.Index(roleOrder, role); i >= 0 {
			return i
		}
		if role == "" {
			return len(roleOrder) + 1
		}
		return len(roleOrder)
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if order := cmp.Compare(rank(a), rank(b)); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})

	line := ""
	for _, role := range ordered {
		models := roles[role].models
		names := make([]string, 0, len(models))
		for model := range models {
			names = append(names, model)
		}
		slices.Sort(names)
		for _, model := range names {
			label := s.mergedStatLabel(model)
			if label == "" {
				label = "未知"
			}
			roleLabel := role
			if i := slices.Index(roleOrder, role); i >= 0 {
				roleLabel = roleLabels[i]
			} else {
				roleLabel = s.mergedStatLabel(role)
			}
			if roleLabel != "" {
				label = roleLabel + "(" + label + ")"
			}
			usage := models[model]
			switch {
			case usage.in > 0 && usage.out > 0:
				label += " 入 " + mergedFormatTokens(usage.in) + "/出 " + mergedFormatTokens(usage.out)
			case usage.in > 0:
				label += " 入 " + mergedFormatTokens(usage.in)
			default:
				label += " 出 " + mergedFormatTokens(usage.out)
			}
			if line == "" {
				line = "🪙 Token：" + label
			} else if utf8.RuneCountInString(line)+3+utf8.RuneCountInString(label) >= mergedStatsLineBudget {
				return line + "…"
			} else {
				line += " · " + label
			}
		}
	}
	return line
}

func (s *Service) mergedStatLabel(value string) string {
	visible := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, value)
	return s.recoveryDiagnostic(visible, 40)
}

func mergedWallMS(task daemonclient.Task) int64 {
	return positiveIntervalMS(task.CreatedAt, task.UpdatedAt)
}

func mergedRunDurationMS(run daemonclient.TaskRun) int64 {
	if run.DurationMS > 0 {
		return run.DurationMS
	}
	if run.Status == "running" || run.Status == "starting" {
		return 0
	}
	return positiveIntervalMS(run.StartedAt, run.FinishedAt)
}

func positiveIntervalMS(start, finish time.Time) int64 {
	if start.IsZero() || finish.IsZero() {
		return 0
	}
	return max(0, finish.Sub(start).Milliseconds())
}

// addMergedCount saturates unusually large wire values so a total cannot wrap.
func addMergedCount(total, value int64) int64 {
	return total + min(value, math.MaxInt64-total)
}

func mergedDurationSuffix(ms int64) string {
	if ms == 0 {
		return ""
	}
	return "（" + mergedFormatDuration(ms) + "）"
}

func mergedFormatDuration(ms int64) string {
	const (
		second = 1000
		minute = 60 * second
		hour   = 60 * minute
		day    = 24 * hour
	)
	switch {
	case ms < second:
		return "<1s"
	case ms < minute:
		return fmt.Sprintf("%ds", ms/second)
	case ms < hour:
		return fmt.Sprintf("%dm", ms/minute)
	case ms < day && ms%hour < minute:
		return fmt.Sprintf("%dh", ms/hour)
	case ms < day:
		return fmt.Sprintf("%dh %dm", ms/hour, ms%hour/minute)
	case ms%day < hour:
		return fmt.Sprintf("%dd", ms/day)
	default:
		return fmt.Sprintf("%dd %dh", ms/day, ms%day/hour)
	}
}

func mergedFormatTokens(n int64) string {
	unit, suffix := int64(1000), "K"
	switch {
	case n < unit:
		return strconv.FormatInt(n, 10)
	case n >= 999_950:
		unit, suffix = 1_000_000, "M"
	}
	step := unit / 10
	tenths := n / step
	if n%step >= step/2 {
		tenths++
	}
	if tenths%10 == 0 {
		return fmt.Sprintf("%d%s", tenths/10, suffix)
	}
	return fmt.Sprintf("%d.%d%s", tenths/10, tenths%10, suffix)
}
