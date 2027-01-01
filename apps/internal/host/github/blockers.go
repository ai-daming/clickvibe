package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// dep is one entry of a blocked_by dependency page.
type dep struct {
	State         string `json:"state"`
	Number        int    `json:"number"`
	RepositoryURL string `json:"repository_url"`
	HTMLURL       string `json:"html_url"`
}

// Blockers returns the open native GitHub dependencies (blocked_by) of the
// given issue, each rendered as owner/repo#number.
func (h *Host) Blockers(ctx context.Context, issueID string) ([]string, error) {
	return h.readBlockers(ctx, issueID, false)
}

func (h *Host) readBlockers(ctx context.Context, issueID string, includeClosed bool) ([]string, error) {
	num, err := issueNumber(issueID)
	if err != nil {
		return nil, err
	}
	out, err := h.gh(ctx, "read blockers", "api", "--paginate",
		"repos/"+h.project.Repo+"/issues/"+num+"/dependencies/blocked_by")
	if err != nil {
		return nil, err
	}

	dec := json.NewDecoder(strings.NewReader(out))
	var refs []string
	seen := false
	for {
		var page []dep
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, &failure{phase: "read blockers", cause: "parse blocked_by response: " + err.Error()}
		}
		seen = true
		if page == nil {
			return nil, &failure{phase: "read blockers", cause: "blocked_by response is null"}
		}
		for _, d := range page {
			switch {
			case strings.EqualFold(d.State, "closed"):
				if !includeClosed {
					continue
				}
				fallthrough
			case strings.EqualFold(d.State, "open"):
				if d.Number <= 0 {
					return nil, &failure{phase: "read blockers", cause: fmt.Sprintf("open dependency: invalid number %d", d.Number)}
				}
				repo, err := depRepo(d)
				if err != nil {
					return nil, &failure{phase: "read blockers", cause: err.Error()}
				}
				refs = append(refs, fmt.Sprintf("%s#%d", repo, d.Number))
			default:
				return nil, &failure{phase: "read blockers", cause: fmt.Sprintf("dependency #%d: unknown state %q", d.Number, d.State)}
			}
		}
	}
	if !seen {
		return nil, &failure{phase: "read blockers", cause: "empty blocked_by response"}
	}
	return refs, nil
}

// depRepo extracts owner/name from a dependency's repository_url, falling
// back to html_url.
func depRepo(d dep) (string, error) {
	for _, u := range []string{d.RepositoryURL, d.HTMLURL} {
		if repo, ok := repoFromURL(u); ok {
			return repo, nil
		}
	}
	return "", fmt.Errorf("dependency #%d: cannot determine repository", d.Number)
}

// repoFromURL parses owner/name out of a GitHub URL whose path starts with
// /repos/ or /owner/name.
func repoFromURL(u string) (string, bool) {
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	i := strings.Index(u, "/")
	if i < 0 {
		return "", false
	}
	parts := strings.Split(strings.Trim(u[i:], "/"), "/")
	if len(parts) >= 3 && parts[0] == "repos" && parts[1] != "" && parts[2] != "" {
		return parts[1] + "/" + parts[2], true
	}
	if len(parts) >= 2 && parts[0] != "repos" && parts[0] != "" && parts[1] != "" {
		return parts[0] + "/" + parts[1], true
	}
	return "", false
}
