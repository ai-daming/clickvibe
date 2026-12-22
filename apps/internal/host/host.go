// Package host binds a project to its external backend: a plain local Git
// repository with GitSocial issue and review messages, or GitHub through gh.
// Open is the only constructor. The caller serializes writes per project;
// hosts never talk to a remote on business reads.
package host

import (
	"fmt"

	"github.com/ai-daming/clickvibe/apps/internal/host/github"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Open returns the host of one project's backend.
func Open(p protocol.Project, dataDir string) (protocol.Host, error) {
	switch p.Kind {
	case "local":
		return openLocal(p, dataDir)
	case "github":
		return github.Open(p)
	default:
		return nil, fmt.Errorf("host open: unknown project kind %q for project %q", p.Kind, p.Name)
	}
}

// CreateRequestBody returns the exact issue body a Create call of the given
// project kind persists for payload: the GitHub backend trims the payload and
// appends the request idempotency marker, the local backend records the
// payload verbatim and keeps the marker only as a label. Create verification
// compares the issue returned by the backend against this form so a replay
// payload cannot adopt a remote issue whose content only shares a prefix.
func CreateRequestBody(kind, payload, requestID string) string {
	switch kind {
	case "github":
		return github.CreateBody(payload, requestID)
	default:
		return payload
	}
}
