// Package host binds a project to its external backend: a plain local Git
// repository with GitSocial issue and review messages, or GitHub through gh.
// Open is the only constructor. The caller serializes writes per project;
// hosts never talk to a remote on business reads.
package host

import (
	"fmt"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/host/github"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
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
