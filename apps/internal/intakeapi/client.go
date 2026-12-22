package intakeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// errFailed is the fixed client-side error. It never carries a status,
// a URL or any other detail of the failed exchange.
var errFailed = errors.New("intake: request failed")

// Failure exposes only fixed diagnostic categories to the Intake process.
// Preserve the opaque client error returned to model tools.
type Failure struct {
	Operation, Reason string
}

func (*Failure) Error() string { return errFailed.Error() }
func (*Failure) Unwrap() error { return errFailed }

func requestFailure(path string, err error) error {
	reason := "upstream request failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "upstream timeout"
	case errors.Is(err, context.Canceled):
		reason = "request canceled"
	}
	return &Failure{strings.TrimPrefix(path, Prefix), reason}
}

// Client calls a Registry over HTTP for exactly one active scope.
type Client struct {
	base         string
	token        string
	scope        string
	archiveToken string
	client       *http.Client
}

// NewClient returns a client for scope on the registry served at server.
func NewClient(server, token, scope string) *Client {
	return &Client{
		base:  strings.TrimSuffix(server, "/"),
		token: token,
		scope: scope,
		client: &http.Client{
			Timeout: callTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("intake: redirects not allowed")
			},
		},
	}
}

func (c *Client) do(ctx context.Context, method, path string, query string, in any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return nil, errFailed
		}
		body = bytes.NewReader(buf)
	}
	full := c.base + path
	if query != "" {
		full += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, method, full, body)
	if err != nil {
		return nil, errFailed
	}
	req.Header.Set("Authorization", authHeader+c.token)
	req.Header.Set(scopeHeader, c.scope)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, requestFailure(path, err)
	}
	defer resp.Body.Close()
	// One byte more than the limit distinguishes an oversized response
	// from one that exactly fits; oversized responses are errors, not
	// silently truncated data.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, requestFailure(path, err)
	}
	if len(data) > maxBody {
		return nil, &Failure{strings.TrimPrefix(path, Prefix), "upstream response too large"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &Failure{strings.TrimPrefix(path, Prefix), fmt.Sprintf("upstream HTTP %d", resp.StatusCode)}
	}
	return data, nil
}

// call performs one JSON exchange: POST with in when it is not nil,
// GET otherwise, and decodes the response into out.
func (c *Client) call(ctx context.Context, path, query string, in, out any) error {
	method := http.MethodGet
	if in != nil {
		method = http.MethodPost
	}
	data, err := c.do(ctx, method, path, query, in)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &Failure{strings.TrimPrefix(path, Prefix), "invalid upstream JSON"}
	}
	return nil
}

// Projects lists the project names visible through the scope. A missing
// field is an error; an empty list is a valid empty slice.
func (c *Client) Projects(ctx context.Context) ([]string, error) {
	var out struct {
		Projects *[]string
	}
	if err := c.call(ctx, Prefix+"projects", "", nil, &out); err != nil {
		return nil, err
	}
	if out.Projects == nil {
		return nil, &Failure{"projects", "missing projects"}
	}
	return *out.Projects, nil
}

// Items lists the issues of one project, without internal details. A
// missing field is an error; an empty list is a valid empty slice.
func (c *Client) Items(ctx context.Context, project string) ([]p.Item, error) {
	var out struct {
		Items *[]p.Item
	}
	q := "project=" + url.QueryEscape(project)
	if err := c.call(ctx, Prefix+"items", q, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		return nil, &Failure{"items", "missing items"}
	}
	return *out.Items, nil
}

// Item returns one issue of one project, without internal details.
func (c *Client) Item(ctx context.Context, project, issue string) (p.Item, error) {
	var it p.Item
	q := "project=" + url.QueryEscape(project) + "&issue=" + url.QueryEscape(issue)
	if err := c.call(ctx, Prefix+"item", q, nil, &it); err != nil {
		return p.Item{}, err
	}
	if it.Issue.ID == "" {
		return p.Item{}, &Failure{"item", "missing issue ID"}
	}
	return it, nil
}

// Create creates an issue through the scope's create callback.
func (c *Client) Create(ctx context.Context, project, title, body, requestID string) (p.Issue, error) {
	var iss p.Issue
	in := createRequest{Project: project, Title: title, Body: body, RequestID: requestID}
	if err := c.call(ctx, Prefix+"create", "", in, &iss); err != nil {
		return p.Issue{}, err
	}
	if iss.ID == "" {
		return p.Issue{}, &Failure{"create", "missing issue ID"}
	}
	return iss, nil
}

// Material fetches one session attachment by id. The payload is binary,
// not JSON.
func (c *Client) Material(ctx context.Context, id string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, Prefix+"material", "id="+url.QueryEscape(id), nil)
}

// IntakeSource returns the project's immutable snapshot facade, reusing the
// same server-side snapshot for the scope's lifetime. Opening only takes
// the snapshot; files are read on demand through the facade.
func (c *Client) IntakeSource(ctx context.Context, project string) (p.Source, error) {
	if err := c.call(ctx, Prefix+"source", "", sourceRequest{Project: project, Op: "open"}, &struct{}{}); err != nil {
		return nil, err
	}
	return remoteSource{c: c, project: project}, nil
}

type remoteSource struct {
	c       *Client
	project string
}

func (r remoteSource) call(ctx context.Context, req sourceRequest) (string, error) {
	req.Project = r.project
	var out struct {
		Text string
	}
	if err := r.c.call(ctx, Prefix+"source", "", req, &out); err != nil {
		return "", err
	}
	return out.Text, nil
}

func (r remoteSource) Files(ctx context.Context, filter string) (string, error) {
	return r.call(ctx, sourceRequest{Op: "files", Filter: filter})
}
func (r remoteSource) Search(ctx context.Context, query string) (string, error) {
	return r.call(ctx, sourceRequest{Op: "search", Query: query})
}
func (r remoteSource) Read(ctx context.Context, path string, start int) (string, error) {
	return r.call(ctx, sourceRequest{Op: "read", Path: path, Start: start})
}
