// Package servercfg loads the clickvibe-server configuration file. The type,
// JSON schema, strict decoding and listen/admin defaults are lifted verbatim
// from apps/cmd/clickvibe-server/main.go so that bootstrap configuration
// preparation and the server entry share one definition instead of a second
// copy of the rules. Startup-only checks (credential environment, data
// directory lock, project authorization) stay in the server entry.
package servercfg

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Config is the server configuration document (server.json).
type Config struct {
	Feishu   connector.FeishuConfig  `json:"feishu"`
	Listen   string                  `json:"listen"`
	DataDir  string                  `json:"data_dir"`
	Admin    string                  `json:"admin"`
	Projects []p.Project             `json:"projects"`
	Board    bool                    `json:"board"`
	Socket   *connector.SocketConfig `json:"feishu_socket"`
	Intake   connector.Endpoint      `json:"intake"`
	// Web Console optional admin login (#995): deliberately default-off;
	// an unset switch keeps the console open exactly as before. Enabling
	// requires an explicit admin username and the console password.
	ConsoleLogin bool `json:"console_login"`
	// Deprecated #952 opt-ins, removed in #999: an old server.json with
	// either field present (true or false) still decodes; both are ignored
	// with a warning keyed on field presence — continuous discussion is now
	// the only route on every channel. Absent fields stay silent.
	WebDiscussion    DeprecatedFlag `json:"web_discussion"`
	FeishuDiscussion DeprecatedFlag `json:"feishu_discussion"`
}

// DeprecatedFlag records whether a deprecated boolean field appeared in the
// JSON document (regardless of its value, which is discarded) so the
// deprecation warning can be raised on presence alone.
type DeprecatedFlag struct{ present bool }

func (f *DeprecatedFlag) UnmarshalJSON(data []byte) error {
	var v bool
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("deprecated boolean field: %w", err)
	}
	f.present = true
	return nil
}

func (f DeprecatedFlag) MarshalJSON() ([]byte, error) {
	return []byte("false"), nil // round-trip only; the value is never read
}

// Load reads and decodes one server configuration file with the entry's
// rules: strict decoding, a single JSON document, the deprecation warning on
// presence, and the listen/admin defaults. It performs no environment or
// filesystem side effects beyond reading the file.
func Load(file string) (Config, error) {
	f, e := os.Open(file)
	if e != nil {
		return Config{}, e
	}
	defer f.Close()
	var cfg Config
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	e = d.Decode(&cfg)
	if e == nil && d.Decode(new(any)) != io.EOF {
		e = fmt.Errorf("unexpected server configuration content")
	}
	if e != nil {
		return Config{}, e
	}
	if cfg.WebDiscussion.present || cfg.FeishuDiscussion.present {
		slog.Warn("web_discussion / feishu_discussion 已废弃并忽略：持续讨论现在是所有渠道的唯一路由")
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8787"
	}
	if !cfg.ConsoleLogin && cfg.Admin == "" {
		cfg.Admin = "admin"
	}
	return cfg, nil
}
