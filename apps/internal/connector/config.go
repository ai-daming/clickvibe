package connector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// FeishuConfig enables the /feishu/webhook channel when any field is set;
// a partially filled block is rejected at startup instead of half-open.
type FeishuConfig struct {
	socketChat        string   // internal SDK channel, never configurable on the public webhook
	BaseURL           string   `json:"base_url"` // optional; mock endpoints for tests
	AppID             string   `json:"app_id"`
	AppSecret         string   `json:"app_secret"`
	VerificationToken string   `json:"verification_token"`
	Project           string   `json:"project"`
	AllowedUsers      []string `json:"allowed_users"`
	Approvers         []string `json:"approvers"`
}

func (f *FeishuConfig) enabled() bool {
	return f.AppID != "" || f.AppSecret != "" || f.VerificationToken != "" ||
		f.Project != "" || len(f.AllowedUsers) > 0 || len(f.Approvers) > 0
}

func (f *FeishuConfig) validate() error {
	if !f.enabled() {
		return nil
	}
	var missing []string
	if f.AppID == "" {
		missing = append(missing, "app_id")
	}
	if f.AppSecret == "" {
		missing = append(missing, "app_secret")
	}
	if f.VerificationToken == "" && f.socketChat == "" {
		missing = append(missing, "verification_token")
	}
	if f.Project == "" {
		missing = append(missing, "project")
	}
	if len(f.AllowedUsers) == 0 && f.socketChat == "" {
		missing = append(missing, "allowed_users")
	}
	if len(missing) > 0 {
		return fmt.Errorf("feishu 配置不完整，缺少 %s", strings.Join(missing, ", "))
	}
	return nil
}

type Endpoint struct {
	URL     string `json:"url"`
	Timeout int    `json:"timeout"`
}
type Config struct {
	health   *channelHealth
	DataDir  string
	Feishu   FeishuConfig
	Intake   Endpoint
	Token    string
	Registry *intakeapi.Registry
	// WebDiscussion opts the Web channel into the post-binding Intake
	// discussion (#952): a conversation that already carries an issue
	// association keeps running Intake rounds (with the associated issue
	// context) instead of refusing. Legacy default (false) keeps the
	// previous routing unchanged.
	WebDiscussion bool
	// FeishuDiscussion opts the Feishu channel into the same capability:
	// ordinary text in a bound topic becomes an Intake round instead of a
	// desk comment. Explicit actions and legacy callbacks are unaffected.
	// Legacy default (false) keeps posting ordinary text as a comment.
	FeishuDiscussion bool
	// discussFn, when set, replaces the HTTP /v1/discuss call. Tests use it
	// to exercise the engine's round handling without a model; production
	// code never sets it.
	discussFn discussFunc
	// streamFn, when set, replaces the discuss call with a streaming one
	// that reports sanitized action events (fixed phase, bounded summary)
	// through emit as they happen, then returns the final response. It is
	// the negotiated streaming form of the same round; a streamFn that
	// emits nothing behaves exactly like discussFn.
	streamFn streamFunc
	// OnRoundUpdate, when set, is notified serially and in order for every
	// round-state change of every conversation (event appended, terminal
	// state reached). It runs outside all engine locks; channels use it to
	// drive progress cards. Terminal states are never superseded: the
	// engine drops late events before notifying.
	OnRoundUpdate func(convID string, rs RoundState)
}

// discussFunc is the signature of the intake discuss call.
type discussFunc func(context.Context, dialog.Request) (dialog.Response, error)

// streamFunc is the negotiated streaming form of discussFunc.
type streamFunc func(context.Context, dialog.Request, func(phase, summary string)) (dialog.Response, error)

func (c Config) timeout() time.Duration {
	if c.Intake.Timeout <= 0 {
		return 210 * time.Second
	}
	return time.Duration(c.Intake.Timeout) * time.Second
}

const maxMessageRunes = 16000

func validateConversationInput(project, text string, atts []Attachment) error {
	if strings.TrimSpace(project) == "" {
		return errors.New("缺少项目")
	}
	if strings.TrimSpace(text) == "" && len(atts) == 0 {
		return errors.New("消息内容为空")
	}
	if len([]rune(text)) > maxMessageRunes {
		return fmt.Errorf("消息超过 %d 字上限", maxMessageRunes)
	}
	if len(atts) > maxAttachments {
		return fmt.Errorf("附件引用最多 %d 个", maxAttachments)
	}
	return nil
}
