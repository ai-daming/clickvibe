package server

// Read-only project identity and delivery-rule projection for /api/status.
// Both facts come from the same configuration and decision rules that
// govern delivery, never from a second copy of the policy logic.

import (
	"bytes"
	"context"
	"net/url"
	"os/exec"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// projectApproval projects the effective human-approval rule for a project.
// It reuses the delivery gate's own validators and target-branch matcher:
//   - manual: every change requires approval (project-wide gate);
//   - branch: the target branch matches a protected-branch pattern, so the
//     whole change is gated;
//   - paths: only candidates touching a protected path are gated;
//   - auto: no configured rule gates the project (per-candidate checks and
//     review still apply);
//   - unknown: a rule cannot be validated, so no automatic conclusion is
//     drawn and the configured lists stay visible with the bounded reason.
//
// Configured patterns are returned verbatim in non-null arrays so partial
// knowledge survives a validation failure.
func projectApproval(pr p.Project) approvalView {
	view := approvalView{
		Mode:              "auto",
		ProtectedBranches: patternList(pr.ProtectedBranches),
		ProtectedPaths:    patternList(pr.ProtectedPaths),
	}
	wide, err := branchApprovalRequirement(pr)
	if err != nil {
		view.Mode = "unknown"
		reason := p.Diagnostic("保护分支规则无效：" + err.Error())
		view.Error = &reason
		return view
	}
	switch {
	case pr.Manual:
		view.Mode = "manual"
	case wide:
		view.Mode = "branch"
	case len(pr.ProtectedPaths) > 0:
		if err := validateProtectedPaths(pr); err != nil {
			view.Mode = "unknown"
			reason := p.Diagnostic("保护路径规则无效：" + err.Error())
			view.Error = &reason
			return view
		}
		view.Mode = "paths"
	}
	return view
}

func patternList(patterns []string) []string {
	out := make([]string, len(patterns))
	copy(out, patterns)
	return out
}

// projectRepo returns the safe, verifiable repository identifier for a
// project: the configured owner/name when present, otherwise the owner/name
// carried by its origin remote. A project without a remote, a local-path
// remote or an unsafe value yields nil so the response never invents a
// repository or exposes local paths and credentials. The origin URL itself
// is never echoed; only its validated owner/name can leave this function.
func projectRepo(ctx context.Context, pr p.Project) *string {
	if slug, ok := safeRepoSlug(pr.Repo); ok {
		return &slug
	}
	if pr.Path == "" {
		return nil
	}
	raw, ok := quietOriginURL(ctx, pr.Path)
	if !ok {
		return nil
	}
	slug, ok := remoteRepoSlug(raw)
	if !ok {
		return nil
	}
	return &slug
}

// quietOriginURL reads the origin URL for the optional repo display. A
// project without an origin (or an unreadable checkout) is simply unknown,
// not an external-operation failure: the status read still answers with all
// other known facts.
func quietOriginURL(ctx context.Context, dir string) (string, bool) {
	if err := ctx.Err(); err != nil {
		return "", false
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	var out limitedOutput
	out.limit = 4096
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.full {
		return "", false
	}
	return strings.TrimSpace(out.b.String()), true
}

type limitedOutput struct {
	b     bytes.Buffer
	limit int
	full  bool
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	if !w.full {
		room := w.limit - w.b.Len()
		if len(p) > room {
			w.b.Write(p[:room])
			w.full = true
		} else {
			w.b.Write(p)
		}
	}
	return len(p), nil
}

// safeRepoSlug accepts exactly the repository identifier shape the console
// displays: owner/name with safe path-segment characters. It rejects local
// paths, URLs, credentials and separators.
func safeRepoSlug(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s != raw || len(s) > 200 {
		return "", false
	}
	if strings.ContainsAny(s, "\\?#%@: \t\r\n") {
		return "", false
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return "", false
	}
	for _, part := range parts {
		if !validRepoPart(part) {
			return "", false
		}
	}
	return s, true
}

func validRepoPart(part string) bool {
	if part == "" || part == "." || part == ".." || len(part) > 100 {
		return false
	}
	for i := 0; i < len(part); i++ {
		c := part[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// remoteRepoSlug extracts only the owner/name identifier from a network
// remote URL. Supported forms are http(s)/ssh/git URLs and scp-like
// [user@]host:path; local paths and file:// URLs are rejected. Any userinfo
// or query in the URL is discarded with the URL and never returned.
func remoteRepoSlug(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", false
	}
	var path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.Opaque != "" {
			return "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "ssh", "git":
		default:
			return "", false
		}
		path = u.Path
	} else {
		if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, ".") || strings.HasPrefix(raw, "~") {
			return "", false
		}
		host, rest, ok := strings.Cut(raw, ":")
		if !ok || host == "" || strings.ContainsAny(host, "/\\") {
			return "", false
		}
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		if host == "" || strings.ContainsAny(host, " \t\r\n") {
			return "", false
		}
		path = rest
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	return safeRepoSlug(path)
}
