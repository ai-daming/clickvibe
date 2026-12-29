package protocol

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ModelFailureKind classifies a model CLI failure so the Runner can decide
// whether to fail over to a fallback command and whether the Server may arm
// an automatic wait.
type ModelFailureKind string

const (
	ModelFailureNone        ModelFailureKind = ""
	ModelFailureRateLimit   ModelFailureKind = "rate_limit"
	ModelFailureQuotaWindow ModelFailureKind = "quota_window"
	ModelFailureBilling     ModelFailureKind = "billing"
	ModelFailureTransient   ModelFailureKind = "transient"
	ModelFailurePermanent   ModelFailureKind = "permanent"
)

// ModelFailure is the structured classification of a single model CLI error.
type ModelFailure struct {
	Provider string
	Kind     ModelFailureKind
	RetryAt  time.Time
}

// ShouldFailover reports whether the Runner should try the next configured
// fallback command for this role.
func (f ModelFailure) ShouldFailover() bool {
	switch f.Kind {
	case ModelFailureRateLimit, ModelFailureQuotaWindow, ModelFailureBilling, ModelFailureTransient:
		return true
	default:
		return false
	}
}

// Waitable reports whether the Server may automatically wait and retry later.
// Billing and permanent refusals require human action or failover only.
func (f ModelFailure) Waitable() bool {
	switch f.Kind {
	case ModelFailureRateLimit, ModelFailureQuotaWindow, ModelFailureTransient:
		return true
	default:
		return false
	}
}

// DetectProvider inspects a raw model CLI argv and returns one of "zhipu",
// "openai", "anthropic", or "generic". Zhipu is checked before binary name
// because `claude -p --model glm-5.3` runs against Zhipu.
func DetectProvider(argv []string) string {
	var provider, model string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--provider" && i+1 < len(argv):
			provider = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--provider="):
			provider = strings.TrimPrefix(arg, "--provider=")
		case arg == "--model" && i+1 < len(argv):
			model = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--model="):
			model = strings.TrimPrefix(arg, "--model=")
		}
	}
	pl := strings.ToLower(provider)
	ml := strings.ToLower(model)
	if strings.Contains(pl, "zai") || strings.Contains(pl, "zhipu") || strings.Contains(pl, "bigmodel") || strings.HasPrefix(ml, "glm-") {
		return "zhipu"
	}
	base := strings.ToLower(CommandName(argv))
	if strings.Contains(pl, "openai") || base == "codex" {
		return "openai"
	}
	if strings.Contains(pl, "anthropic") || base == "claude" {
		return "anthropic"
	}
	return "generic"
}

var (
	// Step 1: deterministic auth/permission/validation/missing-resource
	// refusals. Billing is intentionally excluded and matched in Step 2.
	modelAuthPermanentPatterns = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`http (401|404|422)\b`, `error[:, ]\s*(401|404|422)\b`,
		`bad credentials`, `unauthorized`, `resource not accessible`,
		`permission denied`, `access denied`, `operation not permitted`,
		`invalid (api )?key`, `invalid credentials`, `invalid token`,
		`(repository|repo|project) not found`, `not a git repository`,
		`could not resolve to a`,
	}, "|"))

	modelTrustFailure = regexp.MustCompile(`(?i)(?:self[- ]signed certificate in certificate chain|unable to get local issuer certificate|unable to verify the first certificate)(?: \((?:SELF_SIGNED_CERT_IN_CHAIN|UNABLE_TO_GET_ISSUER_CERT_LOCALLY|UNABLE_TO_VERIFY_LEAF_SIGNATURE)\))?\.?$`)

	// Step 2: billing and balance refusals.
	modelBillingPatterns = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`billing_hard_limit_reached`, `billing`,
		`insufficient funds`, `insufficient balance`, `insufficient_quota`,
		`payment required`, `http 402\b`, `error[:, ]\s*402\b`,
	}, "|"))

	// Zhipu structured codes and Chinese usage-window wording.
	zhipuCode1308Pattern = regexp.MustCompile(`"code"\s*:\s*"?1308"?`)
	zhipuCode1302Pattern = regexp.MustCompile(`"code"\s*:\s*"?1302"?`)
	zhipuQuotaText       = regexp.MustCompile(`已达到.*使用上限|限额将在`)
	zhipuResetTime       = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`)

	// Bare 429 lines produced by CLIs/wrappers (never URL paths or issue numbers).
	bare429Pattern = regexp.MustCompile(`(?i)(?:exit status \d+\s+429[: ]|(?:^|\n)\s*429:\s*)`)

	// Provider-specific rate/limit patterns.
	openaiLimitPattern = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`rate_limit_exceeded`, `rate limit`, `usage limit`, `too many requests`,
		`http 429\b`, `error[:, ]\s*429\b`,
	}, "|"))
	anthropicLimitPattern = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`rate_limit_error`, `usage limit`, `too many requests`,
		`http 429\b`, `error[:, ]\s*429\b`,
	}, "|"))
	anthropicOverloadPattern = regexp.MustCompile(`(?i)(?:overloaded_error|http 529\b|error[:, ]\s*529\b|\b529\b)`)

	genericRateLimitPattern = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`rate limit`, `rate_limited`, `rate_limit_exceeded`, `rate_limit_error`,
		`too many requests`, `http 429\b`, `error[:, ]\s*429\b`,
	}, "|"))

	retryDelayHM = regexp.MustCompile(`(?i)try again in\s+(\d+)h\s*(\d+)m`)
	retryDelayMS = regexp.MustCompile(`(?i)try again in\s+(\d+)m\s*(\d+)s`)
	retryDelayH  = regexp.MustCompile(`(?i)try again in\s+(\d+)h\b`)
	retryDelayM  = regexp.MustCompile(`(?i)try again in\s+(\d+)m\b`)
	retryDelayS  = regexp.MustCompile(`(?i)try again in\s+(\d+)s\b`)
)

// ClassifyModelFailure classifies a model CLI failure text using argv to
// detect the provider and now as the reference time for parsing RetryAt.
func ClassifyModelFailure(argv []string, text string, now time.Time) ModelFailure {
	prov := DetectProvider(argv)
	text = SelectModelFailureEvidence(argv, text)

	// 1. Deterministic auth/permission/validation/missing-resource refusals.
	if modelAuthPermanentPatterns.MatchString(text) {
		return ModelFailure{Provider: prov, Kind: ModelFailurePermanent}
	}

	// 2. Billing and balance refusals.
	if modelBillingPatterns.MatchString(text) {
		return ModelFailure{Provider: prov, Kind: ModelFailureBilling}
	}

	// A CLI trust-chain failure belongs to the model endpoint. Keep TLS
	// verification mandatory and use the existing fallback and bounded
	// external wait, which can resume on a healthy Runner.
	if modelTrustFailure.MatchString(strings.TrimSpace(text)) {
		return ModelFailure{Provider: prov, Kind: ModelFailureTransient}
	}

	// 3. Zhipu structured codes (recognized even when provider is generic/other
	//    because wrappers may hide --model).
	if zhipuCode1308Pattern.MatchString(text) {
		return ModelFailure{
			Provider: prov,
			Kind:     ModelFailureQuotaWindow,
			RetryAt:  parseZhipuReset(text, now),
		}
	}
	if zhipuCode1302Pattern.MatchString(text) {
		return ModelFailure{Provider: prov, Kind: ModelFailureRateLimit}
	}

	switch prov {
	case "zhipu":
		if zhipuQuotaText.MatchString(text) {
			return ModelFailure{
				Provider: prov,
				Kind:     ModelFailureQuotaWindow,
				RetryAt:  parseZhipuReset(text, now),
			}
		}
		if bare429Pattern.MatchString(text) || genericRateLimitPattern.MatchString(text) {
			return ModelFailure{Provider: prov, Kind: ModelFailureRateLimit}
		}
		if TransientWording(text) {
			return ModelFailure{Provider: prov, Kind: ModelFailureTransient}
		}

	case "openai":
		if openaiLimitPattern.MatchString(text) || bare429Pattern.MatchString(text) {
			retryAt := parseRetryDelay(text, now)
			kind := ModelFailureRateLimit
			if !retryAt.IsZero() && retryAt.Sub(now) >= 15*time.Minute {
				kind = ModelFailureQuotaWindow
			}
			return ModelFailure{Provider: prov, Kind: kind, RetryAt: retryAt}
		}
		if TransientWording(text) {
			return ModelFailure{Provider: prov, Kind: ModelFailureTransient}
		}

	case "anthropic":
		if anthropicLimitPattern.MatchString(text) || bare429Pattern.MatchString(text) {
			retryAt := parseRetryDelay(text, now)
			kind := ModelFailureRateLimit
			if !retryAt.IsZero() && retryAt.Sub(now) >= 15*time.Minute {
				kind = ModelFailureQuotaWindow
			}
			return ModelFailure{Provider: prov, Kind: kind, RetryAt: retryAt}
		}
		if anthropicOverloadPattern.MatchString(text) {
			return ModelFailure{Provider: prov, Kind: ModelFailureTransient}
		}
		if TransientWording(text) {
			return ModelFailure{Provider: prov, Kind: ModelFailureTransient}
		}

	default:
		if bare429Pattern.MatchString(text) {
			return ModelFailure{Provider: prov, Kind: ModelFailureRateLimit}
		}
		if TransientWording(text) {
			if genericRateLimitPattern.MatchString(text) {
				return ModelFailure{Provider: prov, Kind: ModelFailureRateLimit}
			}
			return ModelFailure{Provider: prov, Kind: ModelFailureTransient}
		}
	}

	// 4. Default: permanent.
	return ModelFailure{Provider: prov, Kind: ModelFailurePermanent}
}

func parseZhipuReset(text string, now time.Time) time.Time {
	m := zhipuResetTime.FindString(text)
	if m == "" {
		return time.Time{}
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", m, now.Location())
	if err != nil || !t.After(now) {
		return time.Time{}
	}
	return t
}

func parseRetryDelay(text string, now time.Time) time.Time {
	if m := retryDelayHM.FindStringSubmatch(text); m != nil {
		h, _ := strconv.Atoi(m[1])
		min, _ := strconv.Atoi(m[2])
		if d := time.Duration(h)*time.Hour + time.Duration(min)*time.Minute; d > 0 {
			return now.Add(d)
		}
	}
	if m := retryDelayMS.FindStringSubmatch(text); m != nil {
		min, _ := strconv.Atoi(m[1])
		sec, _ := strconv.Atoi(m[2])
		if d := time.Duration(min)*time.Minute + time.Duration(sec)*time.Second; d > 0 {
			return now.Add(d)
		}
	}
	if m := retryDelayH.FindStringSubmatch(text); m != nil {
		h, _ := strconv.Atoi(m[1])
		if d := time.Duration(h) * time.Hour; d > 0 {
			return now.Add(d)
		}
	}
	if m := retryDelayM.FindStringSubmatch(text); m != nil {
		min, _ := strconv.Atoi(m[1])
		if d := time.Duration(min) * time.Minute; d > 0 {
			return now.Add(d)
		}
	}
	if m := retryDelayS.FindStringSubmatch(text); m != nil {
		sec, _ := strconv.Atoi(m[1])
		if d := time.Duration(sec) * time.Second; d > 0 {
			return now.Add(d)
		}
	}
	return time.Time{}
}
