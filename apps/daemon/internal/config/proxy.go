package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Proxy is the startup proxy configuration for daemon child processes.
type Proxy struct {
	URL     string
	NoProxy []string
}

func (p Proxy) Enabled() bool { return p.URL != "" }

var proxyURLUserinfo = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)[^/\s?#"<>]+@`)

// RedactURLCredentials strips userinfo from proxy URLs echoed by child tools.
func (p Proxy) RedactURLCredentials(output string) string {
	if !p.Enabled() {
		return output
	}
	return proxyURLUserinfo.ReplaceAllString(output, "${1}[REDACTED]@")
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
	if !p.Enabled() {
		return base
	}
	bypass := []string{"127.0.0.1", "localhost", "::1"}
	seen := map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true}
	addBypass := func(value string) {
		for item := range strings.SplitSeq(value, ",") {
			item = strings.TrimSpace(item)
			if item != "" && !seen[item] {
				bypass = append(bypass, item)
				seen[item] = true
			}
		}
	}
	env := make([]string, 0, len(base)+8)
	for _, entry := range base {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "NO_PROXY", "no_proxy":
			addBypass(value)
		case "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy":
			// The configured proxy takes precedence.
		default:
			env = append(env, entry)
		}
	}
	for _, item := range p.NoProxy {
		addBypass(item)
	}
	noProxy := strings.Join(bypass, ",")
	return append(env,
		"HTTP_PROXY="+p.URL, "http_proxy="+p.URL,
		"HTTPS_PROXY="+p.URL, "https_proxy="+p.URL,
		"ALL_PROXY="+p.URL, "all_proxy="+p.URL,
		"NO_PROXY="+noProxy, "no_proxy="+noProxy,
	)
}
