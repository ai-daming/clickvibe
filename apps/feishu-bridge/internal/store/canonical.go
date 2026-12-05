package store

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// GitHub identity syntax, consistent with internal/config canonicalization.
// Repository names may legitimately lead with punctuation, e.g. .github.
var (
	githubOwnerRe  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?$`)
	githubRepoName = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`)
)

// canonicalRepo normalizes an owner/name repository to lower case and
// verifies the actual GitHub repository syntax.
func canonicalRepo(repo string) (string, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("repo %q must be owner/name", repo)
	}
	if !githubOwnerRe.MatchString(owner) {
		return "", fmt.Errorf("repo owner %q is not a valid GitHub owner", repo)
	}
	if !githubRepoName.MatchString(name) {
		return "", fmt.Errorf("repo name %q is not a valid GitHub repository name", repo)
	}
	return repo, nil
}

// canonicalIssueKey normalizes an owner/repo#number key: lower-case repo and
// a positive decimal issue number, so #01 and #1 identify the same issue
// while #0 is invalid.
func canonicalIssueKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", errors.New("issue key is required")
	}
	repo, number, ok := strings.Cut(key, "#")
	if !ok {
		return "", fmt.Errorf("issue key %q must be owner/repo#number", key)
	}
	number = strings.TrimSpace(number)
	parsed, err := strconv.ParseUint(number, 10, 64)
	if err != nil || parsed == 0 {
		return "", fmt.Errorf("issue key %q must carry a positive decimal issue number", key)
	}
	canonical, err := canonicalRepo(strings.TrimSpace(repo))
	if err != nil {
		return "", fmt.Errorf("issue key %q invalid: %v", key, err)
	}
	return canonical + "#" + strconv.FormatUint(parsed, 10), nil
}

// issueRepo returns the canonical repository part of an issue key.
func issueRepo(key string) (string, error) {
	canonical, err := canonicalIssueKey(key)
	if err != nil {
		return "", err
	}
	repo, _, _ := strings.Cut(canonical, "#")
	return repo, nil
}

// CanonicalIssueKey normalizes an owner/repo#N key (lower-case repo, positive
// decimal issue number) for callers outside the package: digest scheduling
// matches DependsOn entries and downstream tasks by this canonical form.
func CanonicalIssueKey(key string) (string, error) {
	return canonicalIssueKey(key)
}

// CanonicalRepo normalizes an owner/name repository to lower case and
// verifies GitHub repository syntax.
func CanonicalRepo(repo string) (string, error) {
	return canonicalRepo(repo)
}
