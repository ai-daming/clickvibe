package protocol

import (
	"errors"
	"net/url"
	"strconv"
	"time"
)

// LogQuery narrows one archive read: project/issue scope, then exact
// matches on the profile, kind, agent and session each event records, an
// inclusive lower time bound and an optional newest-N limit. The zero
// query is the unfiltered read every existing caller makes.
type LogQuery struct {
	Project string
	Issue   string
	Profile string    // exact recorded profile ID
	Kind    string    // exact event kind
	Agent   string    // exact member or team agent
	Session string    // exact run marker
	Since   time.Time // inclusive lower bound; zero keeps every clock
	Limit   int       // 0 keeps everything; positive keeps the newest N
}

// The diagnostics state what the parameter needs — a client's raw input
// never comes back in an error message.
var (
	errLogSince = errors.New("since 需要 RFC3339 时间格式")
	errLogLimit = errors.New("limit 需要非负整数")
)

// ParseLogQuery reads the shared parameters from one request's query.
// An unparseable since, a negative or non-numeric limit is an error; an
// absent or empty parameter filters nothing and limit zero is unlimited.
func ParseLogQuery(v url.Values) (LogQuery, error) {
	q := LogQuery{
		Project: v.Get("project"),
		Issue:   v.Get("issue"),
		Profile: v.Get("profile"),
		Kind:    v.Get("kind"),
		Agent:   v.Get("agent"),
		Session: v.Get("session"),
	}
	if raw := v.Get("since"); raw != "" {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return q, errLogSince
		}
		q.Since = at
	}
	if raw := v.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return q, errLogLimit
		}
		q.Limit = n
	}
	return q, nil
}

// Match reports whether one event passes the field constraints and the
// since bound. A since keeps events at or after it — the boundary itself
// included — so an event whose recorded clock is not RFC3339 stays out
// only when a since was actually asked; without one, history with broken
// clocks is still served exactly as before.
func (q LogQuery) Match(e Event) bool {
	if q.Profile != "" && (e.Profile == nil || e.Profile.ID != q.Profile) {
		return false
	}
	if q.Kind != "" && e.Kind != q.Kind {
		return false
	}
	if q.Agent != "" && e.Agent != q.Agent {
		return false
	}
	if q.Session != "" && e.Session != q.Session {
		return false
	}
	if !q.Since.IsZero() {
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil || at.Before(q.Since) {
			return false
		}
	}
	return true
}
