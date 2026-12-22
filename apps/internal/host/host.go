// Package host binds a project to its external backend: a plain local Git
// repository with GitSocial issue and review messages, or GitHub through gh.
// Open is the only constructor. The caller serializes writes per project;
// hosts never talk to a remote on business reads.
package host

import (
	"context"
	"fmt"
	"strings"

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

// RecoverCreate reports the issue an earlier Create call of the given
// project kind produced for requestID, scanning the host's issue list for
// the backend's request marker without writing anything. found is false
// when no issue carries the marker; because a GitHub marker may not be
// visible yet, a miss alone does not prove that no issue was created.
func RecoverCreate(ctx context.Context, h protocol.Host, kind, requestID string) (protocol.Issue, bool, error) {
	issues, err := h.List(ctx)
	if err != nil {
		return protocol.Issue{}, false, err
	}
	switch kind {
	case "github":
		marker := github.RequestMarker(requestID)
		for _, i := range issues {
			if strings.Contains(i.Body, marker) {
				return i, true, nil
			}
		}
	default: // local
		want := requestDigest(requestID)
		for _, i := range issues {
			for _, l := range i.Labels {
				if l == issueLabelScope+":"+want {
					return i, true, nil
				}
			}
		}
	}
	return protocol.Issue{}, false, nil
}

// CreateMissFinal reports whether a RecoverCreate miss proves that no issue
// exists for the request ID, so a retry may safely create again. The local
// backend reads its own store synchronously, so a miss is a fact. GitHub
// search is eventually consistent and omits closed issues, so a miss proves
// nothing there and the caller must stay reconcile-only until the marker
// becomes visible.
func CreateMissFinal(kind string) bool { return kind != "github" }
