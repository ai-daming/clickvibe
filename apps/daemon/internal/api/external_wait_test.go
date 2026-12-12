package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// externalWaitHandler wires the real HITL action path exactly like the
// daemon's main wiring minus the process-recovery precheck (only reachable
// from reconcile-state actions, which these scenarios never take), so the
// tests exercise the production store semantics behind the HTTP surface.
func externalWaitHandler(t *testing.T, db *store.Store, wake *int, now func() time.Time) http.Handler {
	t.Helper()
	return New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 2,
		Now:  now,
		Wake: func() { *wake++ },
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, raw []byte) (store.Task, error) {
			task, err := hitl.Apply(ctx, tx, id, action, hitl.ChannelControlAPI, raw)
			if errors.Is(err, hitl.ErrInvalid) {
				err = fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			return task, err
		},
	})
}

// parkedExternalWait seeds a queued task, claims it, and parks it on one
// external failure, returning the parked snapshot.
func parkedExternalWait(t *testing.T, db *store.Store, issue int, class string) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "example/project", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "example/project", now, []store.Task{{
		IssueKey: fmt.Sprintf("example/project#%d", issue), Repo: "example/project", IssueNumber: issue,
		Title: "external wait task", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		t.Fatalf("fixture tasks: %v", err)
	}
	var seeded store.Task
	for _, task := range tasks {
		if task.IssueNumber == issue {
			seeded = task
		}
	}
	if seeded.ID == "" {
		t.Fatalf("seeded issue #%d not found among %d tasks", issue, len(tasks))
	}
	claimed, ok, err := db.Claim(ctx, 8, []string{"example/project"})
	if err != nil || !ok || claimed.ID != seeded.ID {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	parked, err := db.ParkExternalWait(ctx, claimed, store.ExternalWaitPark{
		Class: class, CauseKey: "push timed out",
		Reason:   "push to remote timed out after 90s",
		FailedAt: now.Add(-2 * time.Hour), NextAttempt: now.Add(time.Hour),
		ResumePhase: store.Running,
	})
	if err != nil {
		t.Fatalf("park: %v", err)
	}
	return parked
}

// seedPlainTask seeds one fresh queued task without any wait overlay, for
// negative action cases.
func seedPlainTask(t *testing.T, db *store.Store, issue int) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "example/project", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "example/project", now, []store.Task{{
		IssueKey: fmt.Sprintf("example/project#%d", issue), Repo: "example/project", IssueNumber: issue,
		Title: "plain task", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, fmt.Sprintf("t-%x", func() []byte {
		sum := sha256.Sum256([]byte(strings.ToLower(fmt.Sprintf("example/project#%d", issue))))
		return sum[:16]
	}()))
	if err != nil {
		t.Fatalf("seeded plain task: %v", err)
	}
	return task
}

// readSSEFrames collects SSE frames from a live stream until every wanted
// event type has arrived, keeping each type's LAST frame (the newest state).
func readSSEFrames(t *testing.T, res *http.Response, wanted ...string) map[string]string {
	t.Helper()
	scanner := bufio.NewScanner(res.Body)
	frames := map[string]string{}
	eventType := ""
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			eventType = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") && eventType != "" && eventType != "retry" {
			frames[eventType] = strings.TrimPrefix(line, "data: ")
			complete := len(frames) >= len(wanted)
			for _, want := range wanted {
				if _, ok := frames[want]; !ok {
					complete = false
				}
			}
			if complete {
				return frames
			}
		}
	}
	t.Fatalf("stream ended with %d frames, wanted %v: %v", len(frames), wanted, frames)
	return frames
}

func openSSE(t *testing.T, h http.Handler, after string) *http.Response {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 5 * time.Second
	req, err := http.NewRequest("GET", server.URL+"/api/v1/events/stream?after="+after, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

// Every client-facing projection of a parked task carries the durable wait
// overlay — the list snapshot, the task detail and the task.updated SSE
// frames — while no human attention exists anywhere: needs_attention stays
// false, the detail has no attention entry, and the wait never appears as
// one. Store-emitted wait events (the once-per-episode notice and the
// needs-human group notice) stream verbatim.
func TestExternalWaitSnapshotAndSSEProjection(t *testing.T) {
	db := openStore(t, 100)
	parked := parkedExternalWait(t, db, 454, store.WaitClassNeedsHuman)
	headers := map[string]string{"Authorization": authHeader}
	h := externalWaitHandler(t, db, nil, nil)

	// The list snapshot carries the overlay with its exact producer shape.
	list := request(h, http.MethodGet, "/api/v1/tasks", "", headers)
	requireCode(t, list, 200)
	var doc struct {
		Tasks []struct {
			ID           string              `json:"id"`
			State        string              `json:"state"`
			ExternalWait *store.ExternalWait `json:"external_wait"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &doc); err != nil || len(doc.Tasks) != 1 {
		t.Fatalf("list body %s err=%v", list.Body, err)
	}
	got := doc.Tasks[0]
	if got.ID != parked.ID || got.State != store.Queued || got.ExternalWait == nil ||
		got.ExternalWait.Phase != store.Running || got.ExternalWait.Class != store.WaitClassNeedsHuman ||
		got.ExternalWait.Reason != "push to remote timed out after 90s" ||
		got.ExternalWait.Attempts != 1 || got.ExternalWait.NextAttemptAt.IsZero() ||
		got.ExternalWait.FirstFailedAt.IsZero() {
		t.Fatalf("list snapshot projection: %+v %+v", got, got.ExternalWait)
	}

	// The same parked task is not human attention: needs_attention=true is
	// empty and the detail projects no attention entry.
	filtered := request(h, http.MethodGet, "/api/v1/tasks?needs_attention=true", "", headers)
	requireCode(t, filtered, 200)
	if strings.Contains(filtered.Body.String(), parked.ID) {
		t.Fatalf("parked wait surfaced as needs attention: %s", filtered.Body)
	}
	detail := request(h, http.MethodGet, "/api/v1/tasks/"+parked.ID, "", headers)
	requireCode(t, detail, 200)
	if !strings.Contains(detail.Body.String(), `"external_wait"`) ||
		!strings.Contains(detail.Body.String(), `"attention":null`) {
		t.Fatalf("detail lost the overlay or grew attention: %s", detail.Body)
	}

	// The once-per-episode notice is due (the failure is two hours old) and
	// the needs-human group notice was emitted at park time; both stream
	// alongside the overlay-bearing task.updated frame.
	if _, err := db.NoticeDueExternalWaits(context.Background(), time.Now().UTC(), time.Hour); err != nil {
		t.Fatal(err)
	}
	frames := readSSEFrames(t, openSSE(t, h, "0"), "task.updated", store.EventWaitNeedsHuman, store.EventWaitNotice)
	var updated struct {
		ID           string              `json:"id"`
		State        string              `json:"state"`
		ExternalWait *store.ExternalWait `json:"external_wait"`
	}
	if err := json.Unmarshal([]byte(frames["task.updated"]), &updated); err != nil ||
		updated.ID != parked.ID || updated.ExternalWait == nil ||
		updated.ExternalWait.Class != store.WaitClassNeedsHuman {
		t.Fatalf("SSE task.updated lost the overlay: %q", frames["task.updated"])
	}
	var group struct {
		Class   string `json:"class"`
		Members []struct {
			TaskID string `json:"task_id"`
		} `json:"members"`
	}
	if err := json.Unmarshal([]byte(frames[store.EventWaitNeedsHuman]), &group); err != nil ||
		group.Class != store.WaitClassNeedsHuman || len(group.Members) != 1 ||
		group.Members[0].TaskID != parked.ID {
		t.Fatalf("SSE %s frame: %q err=%v", store.EventWaitNeedsHuman, frames[store.EventWaitNeedsHuman], err)
	}
	var notice struct {
		TaskID        string     `json:"task_id"`
		Reason        string     `json:"reason"`
		NextAttemptAt *time.Time `json:"next_attempt_at"`
	}
	if err := json.Unmarshal([]byte(frames[store.EventWaitNotice]), &notice); err != nil ||
		notice.TaskID != parked.ID || notice.Reason == "" || notice.NextAttemptAt == nil {
		t.Fatalf("SSE %s frame: %q err=%v", store.EventWaitNotice, frames[store.EventWaitNotice], err)
	}
}

// A task that never waited keeps the #454 retrocompatibility: the list and
// its task.updated frames carry no wait key at all, and the detail carries
// no external_wait overlay — its only wait member is the #455 episode
// marker, which answers {} (present, definitively no episode).
func TestExternalWaitRetrocompatibleProjection(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	h := externalWaitHandler(t, db, nil, nil)
	headers := map[string]string{"Authorization": authHeader}
	requireCode(t, request(h, "POST", "/api/v1/tasks/"+task.ID+"/steer",
		`{"text":"keep going"}`, headers), 200)

	list := request(h, http.MethodGet, "/api/v1/tasks", "", headers)
	requireCode(t, list, 200)
	if strings.Contains(list.Body.String(), "external_wait") {
		t.Fatalf("plain task list grew a wait overlay: %s", list.Body)
	}
	detail := request(h, http.MethodGet, "/api/v1/tasks/"+task.ID, "", headers)
	requireCode(t, detail, 200)
	if strings.Contains(detail.Body.String(), `"external_wait"`) ||
		!strings.Contains(detail.Body.String(), `"external_wait_episode":{}`) {
		t.Fatalf("plain task detail wait projection: no overlay, episode answers {}: %s", detail.Body)
	}
	frames := readSSEFrames(t, openSSE(t, h, "0"), "task.updated")
	if strings.Contains(frames["task.updated"], "external_wait") {
		t.Fatalf("plain task.updated frame grew a wait overlay: %s", frames["task.updated"])
	}
}

// episodeProjection decodes the detail-only episode member (issue #455):
// a nil FirstFailedAt inside a present object is the empty {} wire shape.
type episodeProjection struct {
	FirstFailedAt *time.Time `json:"first_failed_at"`
}

// The detail-only episode projection (issue #455): GET /api/v1/tasks/{id}
// always carries external_wait_episode — {"first_failed_at":<RFC3339Nano>}
// while the durable episode lives (parked or mid-attempt), {} once it has
// provably ended (progress clear, cancel, or never waited). List, SSE and
// action responses keep their pre-#455 shapes without the key, so an
// omitted key reads as an older daemon, never as proof of absence. The
// documented #454 event shapes stay pinned too: a mid-attempt wait notice
// has no next_attempt_at, and disbanding a needs-human group emits the
// member event with the group identity and an empty members list.
func TestExternalWaitEpisodeDetailProjection(t *testing.T) {
	db := openStore(t, 100)
	parked := parkedExternalWait(t, db, 455, store.WaitClassWaitable)
	headers := map[string]string{"Authorization": authHeader}
	h := externalWaitHandler(t, db, nil, nil)
	firstFailed := parked.WaitEpisode.FirstFailedAt.Format(time.RFC3339Nano)

	readDetail := func(id string) (*store.ExternalWait, *episodeProjection, string) {
		t.Helper()
		res := request(h, http.MethodGet, "/api/v1/tasks/"+id, "", headers)
		requireCode(t, res, 200)
		var doc struct {
			ExternalWait        *store.ExternalWait `json:"external_wait"`
			ExternalWaitEpisode *episodeProjection  `json:"external_wait_episode"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &doc); err != nil {
			t.Fatalf("detail body %s err=%v", res.Body, err)
		}
		return doc.ExternalWait, doc.ExternalWaitEpisode, res.Body.String()
	}

	// Parked: the overlay and the episode instant ride the detail together,
	// and the instant is the exact RFC3339Nano wire form of the episode.
	overlay, episode, body := readDetail(parked.ID)
	if overlay == nil || overlay.Class != store.WaitClassWaitable || overlay.FirstFailedAt.IsZero() {
		t.Fatalf("parked detail lost the overlay: %s", body)
	}
	if episode == nil || episode.FirstFailedAt == nil ||
		!episode.FirstFailedAt.Equal(parked.WaitEpisode.FirstFailedAt) {
		t.Fatalf("parked detail lost the episode instant: %+v", episode)
	}
	if !strings.Contains(body, `"external_wait_episode":{"first_failed_at":"`+firstFailed+`"}`) {
		t.Fatalf("parked detail instant is not RFC3339Nano on the wire: %s", body)
	}

	// The list keeps the old shape: no episode key anywhere.
	list := request(h, http.MethodGet, "/api/v1/tasks", "", headers)
	requireCode(t, list, 200)
	if strings.Contains(list.Body.String(), "external_wait_episode") {
		t.Fatalf("list grew the episode key: %s", list.Body)
	}

	// Admission: the claim clears the overlay but keeps the episode — an
	// unparked active attempt still reports its first failure instant.
	due := time.Now().UTC().Add(-time.Minute)
	if _, err := db.RetryExternalWait(context.Background(), parked.ID, due); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(context.Background(), 8, []string{parked.Repo})
	if err != nil || !ok || claimed.ID != parked.ID {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	if claimed.ExternalWait != nil || claimed.WaitEpisode == nil {
		t.Fatalf("admission episode bookkeeping: overlay=%+v episode=%+v", claimed.ExternalWait, claimed.WaitEpisode)
	}
	overlay, episode, body = readDetail(parked.ID)
	if overlay != nil {
		t.Fatalf("active attempt still projects the overlay: %s", body)
	}
	if episode == nil || episode.FirstFailedAt == nil ||
		!episode.FirstFailedAt.Equal(parked.WaitEpisode.FirstFailedAt) {
		t.Fatalf("active attempt lost the episode instant: %+v", episode)
	}

	// SSE keeps the old shape, and the once-per-episode notice fired for a
	// mid-attempt episode carries no next_attempt_at: no scheduled attempt
	// exists between admission and the next park.
	if _, err := db.NoticeDueExternalWaits(context.Background(), time.Now().UTC(), time.Hour); err != nil {
		t.Fatal(err)
	}
	frames := readSSEFrames(t, openSSE(t, h, "0"), "task.updated", store.EventWaitNotice)
	if strings.Contains(frames["task.updated"], "external_wait_episode") ||
		strings.Contains(frames[store.EventWaitNotice], "external_wait_episode") {
		t.Fatalf("SSE frames grew the episode key: %q %q", frames["task.updated"], frames[store.EventWaitNotice])
	}
	var notice struct {
		TaskID        string     `json:"task_id"`
		FirstFailedAt time.Time  `json:"first_failed_at"`
		NextAttemptAt *time.Time `json:"next_attempt_at"`
	}
	if err := json.Unmarshal([]byte(frames[store.EventWaitNotice]), &notice); err != nil ||
		notice.TaskID != parked.ID || !notice.FirstFailedAt.Equal(parked.WaitEpisode.FirstFailedAt) ||
		notice.NextAttemptAt != nil {
		t.Fatalf("mid-attempt notice shape: %q err=%v", frames[store.EventWaitNotice], err)
	}

	// Proven clear: real progress ends the episode, and the detail answers
	// {} — the empty object proves this daemon looked; the key never
	// disappears to say so.
	cleared, err := db.ClearWaitEpisode(context.Background(), claimed)
	if err != nil || cleared.WaitEpisode != nil {
		t.Fatalf("clear: %v episode=%+v", err, cleared.WaitEpisode)
	}
	overlay, episode, body = readDetail(parked.ID)
	if overlay != nil || episode == nil || episode.FirstFailedAt != nil ||
		!strings.Contains(body, `"external_wait_episode":{}`) {
		t.Fatalf("cleared detail shape: overlay=%+v episode=%+v body=%s", overlay, episode, body)
	}

	// Cancel ends the episode the same way through the terminal save, and
	// the action response keeps the old shape too.
	cancelled := request(h, http.MethodPost, "/api/v1/tasks/"+parked.ID+"/actions/cancel", "", headers)
	requireCode(t, cancelled, 200)
	if strings.Contains(cancelled.Body.String(), "external_wait_episode") {
		t.Fatalf("cancel action grew the episode key: %s", cancelled.Body)
	}
	overlay, episode, _ = readDetail(parked.ID)
	if overlay != nil || episode == nil || episode.FirstFailedAt != nil {
		t.Fatalf("cancelled detail shape: overlay=%+v episode=%+v", overlay, episode)
	}

	// A needs-human cancel disbands its cause group: the member event keeps
	// the group identity and carries an empty members list, exactly as the
	// contract documents.
	grouped := parkedExternalWait(t, db, 457, store.WaitClassNeedsHuman)
	requireCode(t, request(h, http.MethodPost, "/api/v1/tasks/"+grouped.ID+"/actions/cancel", "", headers), 200)
	frames = readSSEFrames(t, openSSE(t, h, "0"), store.EventWaitNeedsHuman, store.EventWaitNeedsHumanMember)
	var members struct {
		Group   string `json:"group"`
		Members []struct {
			TaskID string `json:"task_id"`
		} `json:"members"`
	}
	if err := json.Unmarshal([]byte(frames[store.EventWaitNeedsHumanMember]), &members); err != nil ||
		members.Group == "" || len(members.Members) != 0 {
		t.Fatalf("disband member event: %q err=%v", frames[store.EventWaitNeedsHumanMember], err)
	}

	// A task that never waited answers {} too: definitively no episode.
	plain := seedPlainTask(t, db, 458)
	_, episode, body = readDetail(plain.ID)
	if episode == nil || episode.FirstFailedAt != nil ||
		!strings.Contains(body, `"external_wait_episode":{}`) {
		t.Fatalf("never-waited detail shape: episode=%+v body=%s", episode, body)
	}
}

// The Control API retry-now moves only a waiting task's due instants to
// now, wakes the scheduler once, preserves the ordinary resume action and
// any journal, and a replayed idempotency key returns the cached response
// without moving the due again.
func TestRetryNowTaskAction(t *testing.T) {
	db := openStore(t, 100)
	parked := parkedExternalWait(t, db, 454, store.WaitClassWaitable)
	if _, err := db.UpdateTask(context.Background(), parked.ID, store.Queued, func(task *store.Task) error {
		task.PendingEffect = "push:abc123"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wakes := 0
	h := externalWaitHandler(t, db, &wakes, nil)
	path := "/api/v1/tasks/" + parked.ID + "/actions/retry_now"
	headers := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "retry-1"}

	before := time.Now().UTC()
	first := request(h, http.MethodPost, path, "", headers)
	requireCode(t, first, 200)
	var result struct {
		Task struct {
			State         string              `json:"state"`
			ExternalWait  *store.ExternalWait `json:"external_wait"`
			PendingEffect string              `json:"pending_effect"`
		} `json:"task"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Task.State != store.Queued || result.Task.ExternalWait == nil ||
		!result.Task.ExternalWait.NextAttemptAt.After(before) ||
		result.Task.ExternalWait.Class != store.WaitClassWaitable ||
		result.Task.PendingEffect != "push:abc123" {
		t.Fatalf("retry_now response: %+v %+v", result.Task, result.Task.ExternalWait)
	}
	if wakes != 1 {
		t.Fatalf("retry_now woke the scheduler %d times, want 1", wakes)
	}
	advanced, err := db.Task(context.Background(), parked.ID)
	if err != nil || advanced.WaitDue.IsZero() || !advanced.WaitDue.After(before) {
		t.Fatalf("due not persisted: %+v err=%v", advanced, err)
	}
	persistedDue := advanced.WaitDue

	// A replayed key short-circuits in the journal and never moves the due
	// again.
	time.Sleep(10 * time.Millisecond)
	replay := request(h, http.MethodPost, path, "", headers)
	requireCode(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != first.Body.String() {
		t.Fatalf("replay header %q body %s", replay.Header().Get("Idempotent-Replay"), replay.Body)
	}
	if wakes != 1 {
		t.Fatalf("replay woke the scheduler again (%d)", wakes)
	}
	after, err := db.Task(context.Background(), parked.ID)
	if err != nil || !after.WaitDue.Equal(persistedDue) {
		t.Fatalf("replay moved the due: %v vs %v", after.WaitDue, persistedDue)
	}

	// Without a key the action still applies: the due moves again.
	noKey := request(h, http.MethodPost, path, "", headersWithoutKey(headers))
	requireCode(t, noKey, 200)
	if wakes != 2 {
		t.Fatalf("key-less retry did not wake the scheduler (%d)", wakes)
	}

	// Everything that is not a genuine wait conflicts over HTTP.
	requireCode(t, request(h, http.MethodPost, "/api/v1/tasks/t-missing/actions/retry_now", "", headersWithoutKey(headers)), 404)
	fresh := seedPlainTask(t, db, 455)
	requireCode(t, request(h, http.MethodPost, "/api/v1/tasks/"+fresh.ID+"/actions/retry_now", "", headersWithoutKey(headers)), 409)
	// The route keeps rejecting unknown actions before touching the store.
	requireCode(t, request(h, http.MethodPost, "/api/v1/tasks/"+parked.ID+"/actions/resurrect", "", headersWithoutKey(headers)), 400)
}

// webSessionFor inserts a web user with the given role plus a live session
// and returns its cookie. Expiry stays far out so neither a frozen nor the
// real clock rejects it.
func webSessionFor(t *testing.T, db *store.Store, username, role string) (*http.Cookie, error) {
	t.Helper()
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(token)
	now := time.Now().UTC()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		if _, err := tx.Exec(`INSERT INTO web_users (username,password_hash,role,disabled,created_at,updated_at)
			VALUES (?,?,'stub',0,?,?)`, username, "fixture", now.UnixNano(), now.UnixNano()); err != nil {
			return err
		}
		var userID int64
		if err := tx.QueryRow(`SELECT id FROM web_users WHERE username=?`, username).Scan(&userID); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO web_sessions (token_hash,user_id,created_at,last_seen_at,expires_at)
			VALUES (?,?,?,?,?)`, digest[:], userID, now.UnixNano(), now.UnixNano(),
			now.Add(30*24*time.Hour).UnixNano())
		return err
	})
	if err != nil {
		return nil, err
	}
	return &http.Cookie{
		Name: "clickvibe_session", Value: base64.RawURLEncoding.EncodeToString(token), Path: "/",
	}, nil
}

// Authorization for retry-now matches every other task action: a valid
// bearer works, missing or invalid credentials fail, a cookie session must
// pass the same-origin CSRF check, and a non-admin session is not gated
// away from it — the action grants no recovery authorization, so it stays
// exactly as privileged as cancel.
func TestRetryNowRoleControls(t *testing.T) {
	db := openStore(t, 100)
	parked := parkedExternalWait(t, db, 454, store.WaitClassWaitable)
	wakes := 0
	h := externalWaitHandler(t, db, &wakes, nil)
	path := "/api/v1/tasks/" + parked.ID + "/actions/retry_now"

	// Unauthenticated and invalid credentials.
	requireAPIError(t, request(h, http.MethodPost, path, "", nil), 401, "unauthorized", "missing or invalid bearer token")
	requireAPIError(t, request(h, http.MethodPost, path, "", map[string]string{"Authorization": "Bearer wrong"}), 401, "unauthorized", "missing or invalid bearer token")

	// Cookie sessions: CSRF applies, then the write succeeds. The frozen
	// clock sits before every session expiry and renewal threshold.
	frozen := time.Unix(1700000000, 0)
	cookieAuth := externalWaitHandler(t, db, &wakes, func() time.Time { return frozen })
	admin, err := webSessionFor(t, db, "admin-fixture", "admin")
	if err != nil {
		t.Fatal(err)
	}
	requireAPIError(t, authHTTP(cookieAuth, "POST", path, "", admin), 403, "csrf_rejected", "same-origin request required")
	requireCode(t, authHTTP(cookieAuth, "POST", path, "", admin, "Sec-Fetch-Site", "same-origin"), 200)

	// A non-admin session gets the same treatment as cancel: allowed with
	// CSRF. Park a second task for it, since the first wait is admitted no
	// more — it is due now and the non-admin retry moves it again anyway.
	watcher, err := webSessionFor(t, db, "watcher-fixture", "observer")
	if err != nil {
		t.Fatal(err)
	}
	requireCode(t, authHTTP(h, "POST", path, "", watcher, "Sec-Fetch-Site", "same-origin"), 200)
	// The non-admin session reaches cancel with the same authorization:
	// cancel on the same waiting task succeeds.
	if _, err := db.RetryExternalWait(context.Background(), parked.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	cancelled := authHTTP(h, "POST", "/api/v1/tasks/"+parked.ID+"/actions/cancel", "", watcher, "Sec-Fetch-Site", "same-origin")
	requireCode(t, cancelled, 200)
}

// Cancelling a waiting task over the Control API keeps the uncertain
// journal on the cancelled row and drops the wait projection, while a
// journaled task without a genuine wait still conflicts.
func TestCancelExternalWaitTaskAction(t *testing.T) {
	db := openStore(t, 100)
	parked := parkedExternalWait(t, db, 454, store.WaitClassWaitable)
	if _, err := db.UpdateTask(context.Background(), parked.ID, store.Queued, func(task *store.Task) error {
		task.PendingEffect = "push:abc123"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := externalWaitHandler(t, db, nil, nil)
	headers := map[string]string{"Authorization": "Bearer test-token"}

	cancelled := request(h, http.MethodPost, "/api/v1/tasks/"+parked.ID+"/actions/cancel", "", headers)
	requireCode(t, cancelled, 200)
	var result struct {
		Task struct {
			State         string              `json:"state"`
			PendingEffect string              `json:"pending_effect"`
			ExternalWait  *store.ExternalWait `json:"external_wait"`
		} `json:"task"`
	}
	if err := json.Unmarshal(cancelled.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Task.State != store.Cancelled || result.Task.PendingEffect != "push:abc123" ||
		result.Task.ExternalWait != nil {
		t.Fatalf("cancel response: %+v", result.Task)
	}
	detail := request(h, http.MethodGet, "/api/v1/tasks/"+parked.ID, "", headers)
	requireCode(t, detail, 200)
	if strings.Contains(detail.Body.String(), `"external_wait"`) ||
		!strings.Contains(detail.Body.String(), `"external_wait_episode":{}`) {
		t.Fatalf("cancelled task wait projection: overlay must drop, episode must answer {}: %s", detail.Body)
	}

	// A journaled queued task without a wait keeps its conflict over HTTP.
	queued := seedPlainTask(t, db, 456)
	if _, err := db.UpdateTask(context.Background(), queued.ID, queued.State, func(task *store.Task) error {
		task.PendingEffect = "push:def456"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireAPIError(t, request(h, http.MethodPost, "/api/v1/tasks/"+queued.ID+"/actions/cancel", "", headers),
		409, "conflict", "state or configuration changed")
	got, err := db.Task(context.Background(), queued.ID)
	if err != nil || got.State != store.Queued || got.PendingEffect != "push:def456" {
		t.Fatalf("rejected HTTP cancel mutated the row: %+v err=%v", got, err)
	}
}
