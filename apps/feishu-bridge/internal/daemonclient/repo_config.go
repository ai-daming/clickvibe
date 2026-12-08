package daemonclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

type RepoConfig struct {
	Repo   string `json:"repo"`
	ETag   string `json:"etag"`
	Config struct {
		BaseBranch string `json:"base_branch"`
	} `json:"config"`
}

const repoConfigAttempts = 3

// RepoConfig reads the owning Daemon's effective repository config. All
// attempts and their backoff share one deadline.
func (c *Client) RepoConfig(ctx context.Context, repo string) (RepoConfig, error) {
	if !validRepoKey(repo) {
		return RepoConfig{}, fmt.Errorf("%w: repo must be owner/repo", ErrInvalidArgument)
	}
	owner, name, _ := strings.Cut(repo, "/")
	path := "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/config"
	ctx, cancel := context.WithTimeout(ctx, defaultJSONTimeout)
	defer cancel()

	for attempt := 1; ; attempt++ {
		var result RepoConfig
		err := c.doJSON(ctx, http.MethodGet, path, nil, &result)
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			return RepoConfig{}, ctx.Err()
		}
		if attempt == repoConfigAttempts || !transientRepoConfigRead(err) {
			return RepoConfig{}, errors.New(c.ErrorSummary(err))
		}
		timer := time.NewTimer(time.Duration(attempt) * 50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return RepoConfig{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func transientRepoConfigRead(err error) bool {
	var status *Error
	if errors.As(err, &status) {
		if status.Status == http.StatusInternalServerError && status.Code == "invalid_saved_repo_override" {
			return false
		}
		switch status.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	var network net.Error
	return (errors.As(err, &network) && network.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED)
}
