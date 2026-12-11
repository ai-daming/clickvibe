package config

import (
	"encoding/json"
	"fmt"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"net/url"
	"strings"
	"unicode"
)

// Proxy is the startup proxy configuration for daemon child processes.
type Proxy struct {
	URL     string
	NoProxy []string
}

func (p Proxy) Enabled() bool { return p.URL != "" }

// RedactURLCredentials strips userinfo from proxy URLs echoed by child tools.
func (p Proxy) RedactURLCredentials(output string) string {
	if !p.Enabled() {
		return output
	}
	return gitexec.RedactProxyCredentials(output)
}

func parseProxy(raw json.RawMessage) (Proxy, error) {
	var doc struct {
		URL     string   `json:"url"`
		NoProxy []string `json:"no_proxy"`
	}
	if len(raw) == 0 || string(raw) == "null" {
		return Proxy{}, nil
	}
	switch raw[0] {
	case '"':
		if err := json.Unmarshal(raw, &doc.URL); err != nil {
			return Proxy{}, fmt.Errorf("config: proxy must be a string or object")
		}
	case '{':
		if err := decodeConfig(raw, &doc); err != nil {
			// Decoder errors can quote user input, including an unknown key.
			if strings.HasPrefix(err.Error(), "json: unknown field") {
				return Proxy{}, fmt.Errorf("config: proxy object contains an unknown field")
			}
			return Proxy{}, fmt.Errorf("config: proxy object requires a string url and an optional no_proxy array of strings")
		}
	default:
		return Proxy{}, fmt.Errorf("config: proxy must be a string or object")
	}
	if doc.URL == "" {
		if len(doc.NoProxy) != 0 {
			return Proxy{}, fmt.Errorf("config: proxy no_proxy requires a url")
		}
		return Proxy{}, nil
	}
	if strings.ContainsFunc(doc.URL, unicode.IsControl) {
		return Proxy{}, fmt.Errorf("config: proxy url must not contain control characters")
	}
	parsed, err := url.Parse(doc.URL)
	if err != nil {
		return Proxy{}, fmt.Errorf("config: proxy url is invalid")
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return Proxy{}, fmt.Errorf("config: proxy url must use http, https, socks5, or socks5h scheme")
	}
	if parsed.Hostname() == "" {
		return Proxy{}, fmt.Errorf("config: proxy url must have a host")
	}
	// Preserve the URL as configured apart from the scheme's case.
	return Proxy{URL: scheme + doc.URL[len(parsed.Scheme):], NoProxy: doc.NoProxy}, nil
}

// ApplyEnv installs the proxy and merges bypass rules without modifying base.
func (p Proxy) ApplyEnv(base []string) []string {
	return gitexec.ProxyEnv(base, p.URL, p.NoProxy)
}
