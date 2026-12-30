package protocol

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

// RunnerSnapshot is sent independently of claims and lease renewals. A
// missing report never changes whether a Team may run or deliver.
type RunnerSnapshot struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`
	Capacity  int       `json:"capacity"`
	Active    int       `json:"active"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
	// Capabilities is the optional, non-sensitive capability block (#1064).
	// Additive: older Runners omit it and every missing capability reads as
	// unknown — never ready, never unavailable. See runner_capabilities.go.
	Capabilities *RunnerCapabilities `json:"capabilities,omitempty"`
	// PathsSupport and RemotePaths are the optional custom-path push/retest
	// fields (#1082), additive and omitempty: an old Runner omits them and
	// an old Server ignores them. See runner_path_push.go.
	PathsSupport string            `json:"paths_support,omitempty"`
	RemotePaths  *RemotePathReport `json:"remote_paths,omitempty"`
}

// ChannelStatus contains only observed outcomes, never the requests or errors.
type ChannelStatus struct {
	State string     `json:"state"`
	At    *time.Time `json:"at,omitempty"`
}

type Channels struct {
	Intake ChannelStatus `json:"intake"`
	Feishu ChannelStatus `json:"feishu"`
}

var runnerClaimText = regexp.MustCompile(`(?i)[a-f0-9]{48}`)

// RunnerName is display text shared by HTTP headers, notifications and
// status. Drop credential-bearing names entirely, then collapse spacing
// and bound the remaining printable text.
func RunnerName(name string, secrets ...string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) || r == '<' || r == '>' {
			return -1
		}
		return r
	}, name)
	for _, secret := range secrets {
		if secret != "" && strings.Contains(name, secret) {
			return ""
		}
	}
	if credentials.MatchString(name) || runnerClaimText.MatchString(name) {
		return ""
	}
	runes := []rune(strings.Join(strings.Fields(name), " "))
	return string(runes[:min(len(runes), 64)])
}
