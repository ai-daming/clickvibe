// Read-only launch probes: the health liveness probe, the bounded status
// view fetch with its optional console-login Basic retry, and the derived
// facts the launch handoff reports (project presence, per-project eligible
// issue count, Runner association with explicit unavailable observations).
// Every request is bounded, never follows a redirect, and no credential is
// ever echoed into an error, detail or hint.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// launchStatusMaxReply bounds one status answer.
const launchStatusMaxReply = 1 << 20

// launchStatusCredential is the optional console-login credential pair the
// status read may use. Empty fields mean an unauthenticated read only.
type launchStatusCredential struct {
	admin    string
	password string
}

func makeLaunchStatusCredential(cfg *servercfg.Config, adminPW string) launchStatusCredential {
	if cfg == nil || adminPW == "" || !cfg.ConsoleLogin || cfg.Admin == "" {
		return launchStatusCredential{}
	}
	return launchStatusCredential{admin: cfg.Admin, password: adminPW}
}

// probeHealthz reports whether the configured Server answers its liveness
// probe. A connection refused proves no listener: the address is free and
// the error is nil. Any other transport failure leaves the address state
// unknown — returned as the error, because the launch must never start a
// second Server on an unknown answer. Any HTTP answer means occupied.
func probeHealthz(ctx context.Context, serverURL string) (bool, error) {
	if serverURL == "" {
		return false, errors.New("no server address")
	}
	ctx, cancel := context.WithTimeout(ctx, launchProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(serverURL, "/")+"/healthz", nil)
	if err != nil {
		return false, err
	}
	resp, err := probeClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, errors.New("the liveness probe was interrupted")
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return false, nil
		}
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64))
	return true, nil
}

// probeIntakeHealth reads the Intake health endpoint once and reports
// whether the answer carries the Intake's health shape. The endpoint is
// unauthenticated, so this is occupancy evidence only — never identity.
// An error means the occupant could not be probed at all: an unknown.
func probeIntakeHealth(ctx context.Context, addr string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, launchProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		return false, err
	}
	resp, err := probeClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, errors.New("the Intake health probe was interrupted")
		}
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	return err == nil && resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ok", nil
}

// dialLaunch reports whether a TCP address is already listening.
func dialLaunch(ctx context.Context, addr string) bool {
	ctx, cancel := context.WithTimeout(ctx, launchProbeTimeout)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// probeClient is the bounded, redirect-refusing client shared by the launch
// probes: a credential must never be replayed against a redirect target.
func probeClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{DisableKeepAlives: true},
	}
}

// launchStatusView is the bounded projection of GET /api/status (with the
// per-project task summary opt-in) the launch handoff reads.
type launchStatusView struct {
	Runners  []launchRunnerView `json:"runners"`
	Projects []struct {
		Name string `json:"name"`
	} `json:"projects"`
	Channels struct {
		Intake struct {
			State string `json:"state"`
		} `json:"intake"`
	} `json:"channels"`
	ProjectTasks *[]struct {
		Project        string  `json:"project"`
		Running        int     `json:"running"`
		Available      *int    `json:"available,omitempty"`
		AvailableError *string `json:"available_error,omitempty"`
	} `json:"project_tasks,omitempty"`
}

// launchRunnerView is one Runner row of the status view.
type launchRunnerView struct {
	ID     string `json:"id"`
	Online bool   `json:"online"`
	// Capabilities is the optional observation block; its states are fixed
	// enums, so an explicit "unavailable" is stated as such and never read
	// as ready.
	Capabilities *struct {
		ModelLogins []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"model_logins"`
		Entries []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"entries"`
	} `json:"capabilities,omitempty"`
}

// hasProject reports whether the status view carries the named project.
func (v *launchStatusView) hasProject(name string) bool {
	for _, p := range v.Projects {
		if p.Name == name {
			return true
		}
	}
	return false
}

// runnerByID returns the Runner row with the given stable ID, or nil.
func (v *launchStatusView) runnerByID(id string) *launchRunnerView {
	for i := range v.Runners {
		if v.Runners[i].ID == id {
			return &v.Runners[i]
		}
	}
	return nil
}

// intakePresent reports whether the Server's channel view shows a live
// Intake endpoint (a non-empty observed state).
func (v *launchStatusView) intakePresent() bool {
	return v.Channels.Intake.State != ""
}

// unavailableNote renders the Runner's explicitly observed unavailable
// capabilities, or "" when none was observed. Missing fields stay unknown
// and are never reported as unavailable.
func (r *launchRunnerView) unavailableNote() string {
	if r.Capabilities == nil {
		return ""
	}
	var parts []string
	for _, m := range r.Capabilities.ModelLogins {
		if m.State == "unavailable" && m.ID != "" {
			parts = append(parts, "model login "+m.ID+" observed unavailable")
		}
	}
	for _, e := range r.Capabilities.Entries {
		if e.State == "unavailable" && e.ID != "" {
			parts = append(parts, "entry "+e.ID+" observed unavailable")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ") + " (reported by the Runner, not a launch failure)"
}

// fetchLaunchStatus reads the status view once, retrying with the verified
// console-login Basic pair when the console login gate answers 401/403.
func fetchLaunchStatus(ctx context.Context, serverURL string, cred launchStatusCredential) (*launchStatusView, error) {
	url := strings.TrimSuffix(serverURL, "/") + "/api/status?project_tasks=1"
	body, err := launchHTTPGet(ctx, url, "")
	if err != nil {
		if cred.admin != "" && (strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "HTTP 403")) {
			var retry error
			body, retry = launchHTTPGet(ctx, url, cred.basic())
			if retry == nil {
				err = nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
	var view launchStatusView
	if err := json.Unmarshal(body, &view); err != nil {
		return nil, errors.New("the status answer is not readable")
	}
	return &view, nil
}

func (c launchStatusCredential) basic() string {
	if c.admin == "" || c.password == "" {
		return ""
	}
	req := &http.Request{Header: http.Header{}}
	req.SetBasicAuth(c.admin, c.password)
	return req.Header.Get("Authorization")
}

// launchHTTPGet performs one bounded GET with the given Authorization
// header value, never following redirects.
func launchHTTPGet(ctx context.Context, url, authorization string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, launchProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := probeClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("the status read was interrupted")
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the status read answered HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, launchStatusMaxReply))
	if err != nil {
		return nil, errors.New("the status answer is not readable")
	}
	return body, nil
}

// projectAvailableCount returns the imported project's eligible-issue count
// from the authoritative per-project task summary, authenticating with the
// console-login credential when console login is enabled. An error is the
// bounded diagnostic the console itself records; an absent summary row is
// treated as unknown, never as zero.
func projectAvailableCount(ctx context.Context, serverURL, project string, cred launchStatusCredential) (int, error) {
	view, err := fetchLaunchStatus(ctx, serverURL, cred)
	if err != nil {
		return 0, err
	}
	if view.ProjectTasks == nil {
		return 0, errors.New("no per-project task summary in the status answer")
	}
	for _, t := range *view.ProjectTasks {
		if t.Project != project {
			continue
		}
		if t.AvailableError != nil {
			return 0, errors.New(*t.AvailableError)
		}
		if t.Available == nil {
			return 0, errors.New("the summary row carries no available count")
		}
		return *t.Available, nil
	}
	return 0, errors.New("the imported project has no summary row")
}

// creationHandoff states the supported customer entry that creates the
// project's first issue when none is eligible yet. The direct Web creation
// entrance is retired: creation happens either through a requirements
// discussion with the Intake (the console's 需求会话), or natively at the
// project's host. Only verified configuration facts are used, so no entry
// is ever claimed for a project whose host is unknown.
func creationHandoff(cfg *servercfg.Config, project string, withIntake bool) string {
	if withIntake {
		return "start a requirements discussion (需求会话) for project " + project + " in the console and confirm the draft to create the first issue"
	}
	if cfg == nil {
		return "no supported creation entry is known for this project's host; open the console to inspect the project"
	}
	for _, pr := range cfg.Projects {
		if pr.Name != project {
			continue
		}
		switch pr.Kind {
		case "github":
			note := "create the first issue on GitHub: https://github.com/" + pr.Repo + "/issues/new"
			if pr.RequiredLabel != "" {
				note += " and add the required label " + pr.RequiredLabel
			}
			return note
		case "local":
			note := "create the first issue natively in the project repository: gitsocial pm issue create \"<title>\""
			if pr.RequiredLabel != "" {
				note += " -l " + pr.RequiredLabel
			}
			return note
		}
		break
	}
	return "no supported creation entry is known for this project's host; open the console to inspect the project"
}
