// Desk endpoints (#955): the optional trusted Connector-to-Server desk
// capability exposed to Intake through an authenticated callback session.
//
// Trust model: the request body never carries project, conversation,
// identity, closure or series key. DeskScope is constructed here, per
// request, from the session's own registration — Project is the session's
// registered project, Closure is the Connector's own scoped nonsecret
// digest credential, and SeriesKey is the Connector-owned key fixed for
// the conversation at registration. No scope-ish field is taken from the
// body, so an Intake-asserted value can never select or rebind a series.
//
// Authorization is split from recovery: desk-submit requires the explicit
// AllowSubmit flag the Connector sets only on a trusted confirmation
// round; recovery registrations (existing desk series) expose prepare and
// release only. The capability is disabled unless the Connector registered
// the session with a closure credential. Until the Server implements the
// capability, its shell error surfaces as a fixed "not enabled" failure —
// never as a failed authorized write.
package intakeapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// DeskRecordFunc is the Connector hook that durably records the confirmed
// item→issue facts of one prepare/release result before any release may be
// requested. A returned error keeps the release refused downstream: a
// failed association save can never become a release.
type DeskRecordFunc func(revision p.DeskRevision, items []p.DeskItemResult) error

// DeskOpenFunc is the Connector hook that durably records the minimal
// provenance of an accepted DeskSubmit (the accepted revision) at the true
// confirmation/callback boundary. A failure here is recoverable — the
// Server's own durable authorization covers the restart window — so it
// never undoes or hides the confirmed submission.
type DeskOpenFunc func(revision p.DeskRevision) error

// DeskGuardFunc is the Connector hook that verifies, before a release is
// dispatched, that every requested item key's association was durably
// recorded under exactly this revision, and returns the Connector's
// complete durable item-key→issue mapping for that revision (withdrawn
// entries excluded). A returned error refuses the release before it
// reaches the Server.
type DeskGuardFunc func(revision p.DeskRevision, keys []string) (map[string]string, error)

// DeskOptions carries the optional trusted bindings of one registered
// session. Closure, SeriesKey and the hooks are Connector-owned; the
// archive fields keep the original-conversation binding of RegisterScoped.
type DeskOptions struct {
	ArchiveToken string
	ArchiveScope *p.IntakeScope
	Create       func(context.Context, string, string, string) (p.Issue, error)
	Material     func(string) ([]byte, error)
	// Closure is the Connector's own scoped nonsecret digest credential.
	// Empty keeps the desk endpoints disabled for the session.
	Closure string
	// SeriesKey is the Connector-owned stable series key fixed for the
	// conversation. Empty keeps the desk endpoints disabled.
	SeriesKey string
	// AllowSubmit is set only on a trusted explicit confirmation round:
	// without it desk-submit stays disabled and only prepare/release of the
	// existing series are exposed (recovery).
	AllowSubmit bool
	// KnownRev is the Connector's durable current revision read at
	// registration (its open-series provenance). desk-submit refuses a
	// strictly older revision as superseded before reaching the Server;
	// the identical replay of the current revision stays possible and the
	// Server's own CAS remains the authority.
	KnownRev p.DeskRevision
	// Record persists confirmed item facts; GuardRelease refuses a release
	// whose associations are not durably recorded under this revision.
	Record       DeskRecordFunc
	GuardRelease DeskGuardFunc
	// OpenSeries records the accepted revision after a confirmed submit.
	OpenSeries DeskOpenFunc
}

// Fixed, bounded, redacted diagnostics for the two association-failure
// stages. Each names the affected stage and the recovery method — retry
// desk-prepare to restore the association under the already-confirmed
// issue numbers, then release — and carries no item key, issue number or
// storage-cause detail.
const (
	deskDiagPrepareRecord = "desk-prepare: 关联保存失败（阶段 record）；工单编号已确认，请重试 desk-prepare 以恢复原编号的关联，再用 desk-release 放行"
	deskDiagReleaseGuard  = "desk-release: 放行已拒绝（阶段 guard）；关联尚未落盘，请先重试 desk-prepare 以恢复原编号的关联，再用 desk-release 放行"
)

// writeDeskUnavailable answers 503 with the fixed bounded diagnostic body.
// The status stays 503 — the same category the sentinel uses — only the
// body now names the stage and the recovery method.
func writeDeskUnavailable(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: msg})
}

// deskDesk is the Server desk slice the endpoints dispatch onto. The
// Server's desk shell defines the methods from wave 1, so the type
// assertion succeeds there while any other desk keeps the endpoints
// explicitly unavailable.
type deskDesk interface {
	DeskSubmit(context.Context, p.DeskSubmitRequest) (p.DeskSubmitResult, error)
	DeskPrepare(context.Context, p.DeskScope, p.DeskRevision) (p.DeskPrepareResult, error)
	DeskRelease(context.Context, p.DeskReleaseRequest) (p.DeskReleaseResult, error)
}

// deskSubmitRequest/deskPrepareRequest/deskReleaseRequest are shared by the
// client and the server. They deliberately carry no project, conversation,
// identity, credential or series field: the scope is built from the session
// alone.
type deskSubmitRequest struct {
	Revision p.DeskRevision     `json:"revision"`
	CAS      p.DeskRevision     `json:"cas"`
	Items    []p.DeskItemIntent `json:"items"`
}

type deskPrepareRequest struct {
	Revision p.DeskRevision `json:"revision"`
}

type deskReleaseRequest struct {
	Revision p.DeskRevision `json:"revision"`
	Keys     []string       `json:"keys"`
	// Associations is filled in server-side from the Connector's guard, so
	// the complete durable revision map travels with its own provenance.
	Associations map[string]string `json:"associations,omitempty"`
}

// RegisterDesk registers one project-scoped session with the optional desk
// capability and returns its scope plus a release function that invalidates
// the scope immediately. It is the full registration; RegisterScoped
// delegates to it without a closure, keeping the desk endpoints disabled.
func (r *Registry) RegisterDesk(project string, desk p.Desk, opts DeskOptions) (string, func()) {
	if r == nil || desk == nil || project == "" {
		return "", func() {}
	}
	scope := rand.Text()
	var bound *p.IntakeScope
	if opts.ArchiveScope != nil && opts.ArchiveScope.Valid() == nil {
		copy := *opts.ArchiveScope
		bound = &copy
	}
	r.mu.Lock()
	r.sessions[scope] = &session{
		project:      project,
		desk:         desk,
		create:       opts.Create,
		material:     opts.Material,
		archiveToken: opts.ArchiveToken,
		archiveScope: bound,
		deskClosure:  opts.Closure,
		deskSeries:   opts.SeriesKey,
		deskSubmitOK: opts.AllowSubmit,
		deskRecord:   opts.Record,
		deskGuard:    opts.GuardRelease,
		deskOpen:     opts.OpenSeries,
		deskKnownRev: opts.KnownRev,
	}
	r.mu.Unlock()
	return scope, func() {
		r.mu.Lock()
		delete(r.sessions, scope)
		r.mu.Unlock()
	}
}

// RegisteredDesks reports how many desk sessions are currently registered.
// Capability-lifecycle observation: tests use it to assert that a failed or
// aborted round revoked its one-turn callback capability; production paths
// never read it.
func (r *Registry) RegisteredDesks() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// serveDesk dispatches one desk endpoint. Every check that keeps the
// capability optional, trusted and split from recovery happens before any
// Server call.
func (r *Registry) serveDesk(w http.ResponseWriter, ctx context.Context, rest string, sess *session, submitIn deskSubmitRequest, prepareIn deskPrepareRequest, releaseIn deskReleaseRequest) {
	if sess.deskClosure == "" || sess.deskSeries == "" {
		writeErr(w, http.StatusForbidden)
		return
	}
	ops, ok := sess.desk.(deskDesk)
	if !ok {
		writeErr(w, http.StatusBadGateway)
		return
	}
	// The scope is always rebuilt here from the session's own registration:
	// project, series and closure come from the Connector, never from the
	// body.
	scope := p.DeskScope{Project: sess.project, SeriesKey: sess.deskSeries, Closure: sess.deskClosure}
	switch rest {
	case "desk-submit":
		if !sess.deskSubmitOK {
			// Only a trusted explicit confirmation round may submit a new
			// revision; recovery registrations cannot add or withdraw work.
			writeErr(w, http.StatusForbidden)
			return
		}
		if submitIn.Revision < 1 || submitIn.CAS < 0 || len(submitIn.Items) == 0 {
			writeErr(w, http.StatusBadRequest)
			return
		}
		if sess.deskKnownRev > 0 && submitIn.Revision < sess.deskKnownRev {
			// Superseded at the real callback entry: the Connector durably
			// recorded a strictly newer accepted revision, so a replayed older
			// confirmation can never write again. The identical replay of the
			// current revision stays possible — the Server remains the single
			// authority for what is current; this fence only refuses what is
			// definitively older, with the same structured conflict shape the
			// Server uses — nothing reached the desk.
			writeDeskResult(w, p.DeskSubmitResult{}, &p.DeskError{
				Revision: sess.deskKnownRev,
				Conflicts: []p.DeskConflict{{Reason: p.DeskConflictStaleRevision,
					Detail: "superseded by the connector's accepted revision"}},
			})
			return
		}
		res, err := ops.DeskSubmit(ctx, p.DeskSubmitRequest{
			Scope: scope, Revision: submitIn.Revision, CAS: submitIn.CAS, Items: submitIn.Items,
		})
		if err == nil && sess.deskOpen != nil {
			// Minimal durable provenance at the confirmation/callback
			// boundary. A failed save is recoverable and never undoes the
			// confirmed submission: the result stays the confirmed host fact
			// while the bounded warning names the affected phase, and the
			// restart window is covered by desk-prepare's recover-current.
			if oerr := sess.deskOpen(res.Revision); oerr != nil {
				res.Warnings = append(res.Warnings,
					"connector: desk series open record save failed (phase open); recovery continues from the server's current revision")
			}
		}
		writeDeskResult(w, res, err)
	case "desk-prepare":
		if prepareIn.Revision < 0 {
			writeErr(w, http.StatusBadRequest)
			return
		}
		res, err := ops.DeskPrepare(ctx, scope, prepareIn.Revision)
		if err == nil {
			// The association save is fenced on the exact revision. Revision
			// 0 is the recover-current entry: the Server's answer names the
			// authoritative current revision, and the facts are recorded
			// under only that revision — a locally remembered revision is
			// never consulted.
			if prepareIn.Revision == 0 && res.Revision < 1 {
				writeErr(w, http.StatusBadGateway)
				return
			}
			if prepareIn.Revision != 0 && res.Revision != prepareIn.Revision {
				writeErr(w, http.StatusBadGateway)
				return
			}
			if sess.deskRecord != nil {
				// Record the confirmed facts before the caller can request
				// any release; a failed save is a 503, so a release for
				// these items is refused downstream until the associations
				// are durable.
				if rerr := sess.deskRecord(res.Revision, res.Items); rerr != nil {
					// The prepare already succeeded server-side — the issue
					// numbers exist — so the diagnostic names the record stage
					// and the recovery method; a release for these items stays
					// refused downstream until the associations are durable.
					writeDeskUnavailable(w, deskDiagPrepareRecord)
					return
				}
			}
		}
		writeDeskResult(w, res, err)
	case "desk-release":
		if releaseIn.Revision < 1 || len(releaseIn.Keys) == 0 {
			writeErr(w, http.StatusBadRequest)
			return
		}
		if sess.deskGuard == nil {
			// No trusted guard, no release: request-supplied association
			// evidence is never a fallback.
			writeErr(w, http.StatusForbidden)
			return
		}
		assoc, gerr := sess.deskGuard(releaseIn.Revision, releaseIn.Keys)
		if gerr != nil {
			// Refused before dispatch: an association that was not
			// durably recorded never releases, not even partially. The
			// diagnostic names the guard stage and the recovery method.
			writeDeskUnavailable(w, deskDiagReleaseGuard)
			return
		}
		releaseIn.Associations = assoc
		res, err := ops.DeskRelease(ctx, p.DeskReleaseRequest{
			Scope: scope, Revision: releaseIn.Revision, Keys: releaseIn.Keys,
			Associations: releaseIn.Associations,
		})
		if err == nil {
			if res.Revision != releaseIn.Revision {
				writeErr(w, http.StatusBadGateway)
				return
			}
			if sess.deskRecord != nil {
				// Release outcomes are recorded too; the release itself is
				// already confirmed server-side, so a record failure here
				// keeps the successful host fact and surfaces a bounded
				// warning with the affected phase instead of being hidden.
				if rerr := sess.deskRecord(releaseIn.Revision, res.Items); rerr != nil {
					res.Warnings = append(res.Warnings,
						"connector: release record save failed (phase record); the confirmed releases stay authoritative")
				}
			}
		}
		writeDeskResult(w, res, err)
	}
}

// writeDeskResult maps only the error categories that exist on this
// surface: the shared "not enabled" sentinel (503, capability not enabled
// yet), a structured pre-write conflict (409, DeskError body preserved),
// and every other failure (502, fixed upstream text — never a detail of
// the exchange). Payload conflicts travel inside the result bodies.
func writeDeskResult(w http.ResponseWriter, res any, err error) {
	if err != nil {
		var derr *p.DeskError
		if errors.As(err, &derr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(derr)
			return
		}
		if errors.Is(err, p.ErrDeskNotEnabled) {
			writeErr(w, http.StatusServiceUnavailable)
			return
		}
		writeErr(w, http.StatusBadGateway)
		return
	}
	writeJSON(w, res)
}

// DeskSubmit authorizes the full item set of one series under a new
// monotonic revision. The scope — including the series key — is bound to
// this client's session; a 409 response carries the structured pre-write
// conflicts as *p.DeskError.
func (c *Client) DeskSubmit(ctx context.Context, revision, cas p.DeskRevision, items []p.DeskItemIntent) (p.DeskSubmitResult, error) {
	var out p.DeskSubmitResult
	err := c.deskCall(ctx, Prefix+"desk-submit", deskSubmitRequest{Revision: revision, CAS: cas, Items: items}, &out)
	return out, err
}

// DeskPrepare validates and reconciles one revision, creating pending
// items independently. Revision 0 is the recover-current entry: the Server
// resolves its authoritative current revision and answers under it.
func (c *Client) DeskPrepare(ctx context.Context, revision p.DeskRevision) (p.DeskPrepareResult, error) {
	var out p.DeskPrepareResult
	err := c.deskCall(ctx, Prefix+"desk-prepare", deskPrepareRequest{Revision: revision}, &out)
	return out, err
}

// DeskRelease removes the temporary-ignore label of the named items whose
// associations are durably recorded under this revision.
func (c *Client) DeskRelease(ctx context.Context, revision p.DeskRevision, keys []string) (p.DeskReleaseResult, error) {
	var out p.DeskReleaseResult
	err := c.deskCall(ctx, Prefix+"desk-release", deskReleaseRequest{Revision: revision, Keys: keys}, &out)
	return out, err
}

// deskCall performs one desk JSON exchange and decodes a 409 body back
// into the structured *p.DeskError so pre-write conflicts survive the
// callback.
func (c *Client) deskCall(ctx context.Context, path string, in, out any) error {
	data, status, err := c.doStatus(ctx, http.MethodPost, path, "", in)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		var derr p.DeskError
		if json.Unmarshal(data, &derr) != nil {
			return &Failure{strings.TrimPrefix(path, Prefix), "invalid conflict JSON"}
		}
		return &derr
	}
	if status == http.StatusServiceUnavailable {
		// A 503 on this surface is either the fixed "not enabled" sentinel
		// (no JSON body) or one of the fixed association-failure diagnostics.
		// The body is server-authored, bounded and redacted; it is capped
		// again client-side and never replaces the status in the reason.
		reason := fmt.Sprintf("upstream HTTP %d", status)
		var body struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &body) == nil && body.Error != "" {
			if len(body.Error) > 512 {
				body.Error = body.Error[:512]
			}
			reason += ": " + body.Error
		}
		return &Failure{strings.TrimPrefix(path, Prefix), reason}
	}
	if status != http.StatusOK {
		return &Failure{strings.TrimPrefix(path, Prefix), fmt.Sprintf("upstream HTTP %d", status)}
	}
	if json.Unmarshal(data, out) != nil {
		return &Failure{strings.TrimPrefix(path, Prefix), "invalid upstream JSON"}
	}
	return nil
}

// doStatus is do without the status collapse: it returns the bounded body
// and the HTTP status so desk callers can decode structured errors.
func (c *Client) doStatus(ctx context.Context, method, path, query string, in any) ([]byte, int, error) {
	var body io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return nil, 0, errFailed
		}
		body = bytes.NewReader(buf)
	}
	full := c.base + path
	if query != "" {
		full += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, method, full, body)
	if err != nil {
		return nil, 0, errFailed
	}
	req.Header.Set("Authorization", authHeader+c.token)
	req.Header.Set(scopeHeader, c.scope)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, requestFailure(path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, 0, requestFailure(path, err)
	}
	if len(data) > maxBody {
		return nil, resp.StatusCode, &Failure{strings.TrimPrefix(path, Prefix), "upstream response too large"}
	}
	return data, resp.StatusCode, nil
}
