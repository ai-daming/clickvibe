package intake

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Config mirrors the server-side intake configuration block.
type Config struct {
	// DataDir is the server's standalone data directory. Empty keeps all
	// state in memory (unit tests).
	DataDir string `json:"data_dir"`
	// Model is the model CLI argv. Empty disables AI drafting; direct
	// issue creation and desk queries keep working.
	Model []string `json:"model"`
	// Optional hints for projects with multiple versions or applications.
	Sources map[string]SourceConfig `json:"sources,omitempty"`
	// ModelTimeout bounds one model CLI execution, seconds. 0 selects the
	// default (90s).
	ModelTimeout int          `json:"model_timeout"`
	Feishu       FeishuConfig `json:"feishu"`
}

type SourceConfig struct {
	Revision string `json:"revision,omitempty"` // full deployed commit SHA, otherwise use the project base
	Entry    string `json:"entry,omitempty"`    // repository path of the deployed entry point
}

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

const (
	defaultModelTimeout = 90 * time.Second
	maxTitleRunes       = 300
	maxBodyRunes        = 64000
	maxMessageRunes     = 16000
	maxAttachments      = 10
)

// Attachment is a verifiable reference the proposer explicitly provides
// (a repo path, a URL). Contents are never fetched or auto-published.
type Attachment struct {
	Name string `json:"name"`
	Ref  string `json:"ref"`
}

func (c Config) modelTimeout() time.Duration {
	if c.ModelTimeout <= 0 {
		return defaultModelTimeout
	}
	return time.Duration(c.ModelTimeout) * time.Second
}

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

func validateIssueDraft(title, body string) error {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if title == "" {
		return errors.New("标题为空")
	}
	if len([]rune(title)) > maxTitleRunes {
		return fmt.Errorf("标题超过 %d 字上限", maxTitleRunes)
	}
	if body == "" {
		return errors.New("正文为空")
	}
	if len([]rune(body)) > maxBodyRunes {
		return fmt.Errorf("正文超过 %d 字上限", maxBodyRunes)
	}
	return nil
}
