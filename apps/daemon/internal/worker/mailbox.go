package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"github.com/google/uuid"
)

const (
	mailboxPoll      = 25 * time.Millisecond
	mailboxHeartbeat = 2 * time.Second
	mailboxStale     = 15 * time.Second
	requestFileMax   = 32 << 20 // A 4 MiB decoded prompt can expand when JSON-escaped.
	heartbeatName    = "heartbeat"
)

type requestEnvelope struct {
	Context string  `json:"context"`
	Request Request `json:"request"`
}

func openMailbox(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, errors.New("worker endpoint must be a canonical absolute directory")
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if canonical != dir {
		return nil, errors.New("worker endpoint cannot be a symlink")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || !opened.IsDir() || opened.Mode().Perm() != 0o700 {
		_ = root.Close()
		return nil, errors.New("worker endpoint must be a private 0700 directory")
	}
	return root, nil
}

// transportOutcome reports a final CLI-side failure. Once request bytes
// were submitted for a mutation, the outcome is unknowable and the Lead
// must check worker status before resubmitting; the underlying cause
// stays wrapped so errors.Is checks keep working.
func transportOutcome(req Request, sent bool, err error) error {
	if req.Op == recordOp && sent {
		return fmt.Errorf("Worker verification IPC: request %s was sent without a confirmed reply: %w", req.RequestID, err)
	}
	if isMutation(req.Op) && sent {
		return fmt.Errorf("worker: request %s was sent but its outcome is unknown; check worker status before resubmitting: %w", req.RequestID, err)
	}
	return fmt.Errorf("worker: request %s was not delivered: %w", req.RequestID, err)
}

// postTo is the standalone mailbox caller wrapper: it preserves the
// historical transportOutcome wrapping on top of one postToAttempt.
func postTo(ctx context.Context, dir, token string, req Request) (Response, error) {
	resp, err, sent := postToAttempt(ctx, dir, token, req)
	if err == nil {
		return resp, nil
	}
	return Response{}, transportOutcome(req, sent, err)
}

// postToAttempt performs one mailbox delivery attempt and reports whether
// the request file was durably published, so callers can distinguish a
// submitted mutation with an unknown outcome from a request that never
// reached the mailbox. The returned error carries no outcome prefix; the
// caller adds the final phrasing exactly once.
func postToAttempt(ctx context.Context, dir, token string, req Request) (Response, error, bool) {
	if token == "" {
		return Response{}, fmt.Errorf("worker: %s is not set", envToken), false
	}
	// A cancelled caller must never publish anything: before cancellation
	// the outcome stays fully known (nothing was sent).
	if err := ctx.Err(); err != nil {
		return Response{}, ctx.Err(), false
	}
	if req.RequestID != "" && !isRequestID(req.RequestID) {
		return Response{}, errors.New("worker: request id must be a UUID"), false
	}
	root, err := openMailbox(dir)
	if err != nil {
		return Response{}, fmt.Errorf("open worker endpoint: %w", err), false
	}
	defer root.Close()
	ID := req.RequestID
	if ID == "" {
		ID = uuid.NewString()
	}
	if actorID, ok := workerTalkTeamCredential(token, req.Op); ok {
		// Worker-signed talk/team requests from two Workers may share one
		// client request UUID. Namespace only their mailbox filenames so
		// neither can claim the other's request or stored reply.
		ID = workerScopedRequestID(actorID, ID)
	}
	request, claim, reply := fileNames(ID)
	data, err := json.Marshal(requestEnvelope{Context: recordContext(token, req), Request: req})
	if err != nil {
		return Response{}, err, false
	}
	if len(data) > requestFileMax {
		return Response{}, errors.New("worker request exceeds 32 MiB"), false
	}
	if err := writeAtomic(root, request, data); err != nil {
		return Response{}, err, false
	}
	// The request file is durably in the mailbox from here on: a cancelled
	// or timed-out wait means the outcome is unknown and the Lead must
	// check worker status before resubmitting. errors.Is still matches
	// the underlying cancellation cause.
	defer func() {
		_ = root.Remove(request)
		_ = root.Remove(claim)
		_ = root.Remove(reply)
	}()

	ticker := time.NewTicker(mailboxPoll)
	defer ticker.Stop()
	health := time.NewTicker(time.Second)
	defer health.Stop()
	lastChange := time.Now()
	var lastBeat time.Time
	for {
		data, err := readRegular(root, reply, maxResponseBytes)
		if err == nil {
			var response Response
			err = json.Unmarshal(data, &response)
			return response, err, true
		}
		if !errors.Is(err, os.ErrNotExist) {
			return Response{}, err, true
		}
		select {
		case <-ctx.Done():
			// The request file is already durable: report the raw cause so
			// the caller adds the outcome phrasing exactly once.
			return Response{}, ctx.Err(), true
		case <-ticker.C:
		case <-health.C:
			if _, err := os.Lstat(dir); err != nil {
				return Response{}, errors.New("worker task endpoint closed"), true
			}
			if info, err := root.Lstat(heartbeatName); err == nil && !info.ModTime().Equal(lastBeat) {
				lastChange, lastBeat = time.Now(), info.ModTime()
			}
			if time.Since(lastChange) >= mailboxStale {
				return Response{}, errors.New("worker endpoint stopped responding"), true
			}
		}
	}
}

func fileNames(id string) (request, claim, reply string) {
	return "req-" + id + ".json", "claimed-" + id + ".json", "res-" + id + ".json"
}

// workerTalkTeamScope is the deterministic domain for namespacing
// Worker-signed talk/team mailbox filenames. It is separate from the
// request UUID so the envelope and signature keep carrying the original ID.
var workerTalkTeamScope = uuid.NewSHA1(uuid.NameSpaceURL, []byte("clickvibe/worker/talk-team"))

// workerScopedRequestID derives the mailbox file UUID for one Worker's
// talk/team request from its identity and the original request UUID.
func workerScopedRequestID(actorID, requestID string) string {
	return uuid.NewSHA1(workerTalkTeamScope, []byte(actorID+"\x00"+requestID)).String()
}

// workerTalkTeamCredential reports whether a credential is a Worker
// identity for a talk/team request and returns that actor ID.
func workerTalkTeamCredential(credential, op string) (string, bool) {
	if op != talkOp && op != teamOp && !personalOp(op) {
		return "", false
	}
	actorID, _, ok := strings.Cut(credential, ".")
	if !ok || !strings.HasPrefix(actorID, "w-") || !isRequestID(strings.TrimPrefix(actorID, "w-")) {
		return "", false
	}
	return actorID, true
}

// authenticateMailboxClaim authenticates one claimed envelope and returns
// the request ID the manager must dispatch. Worker-signed talk/team requests
// authenticate their original request UUID, then the claimed filename must be
// exactly that Worker's scoped UUID. Every other request keeps the legacy
// filename UUID rule and may not disagree with an explicit request ID.
func authenticateMailboxClaim(ctx context.Context, env requestEnvelope, fileID string, auth taskAuthorization) (context.Context, string, bool) {
	if actorID, ok := workerTalkTeamCredential(env.Context, env.Request.Op); ok {
		original := env.Request.RequestID
		actorCtx, ok := auth.authenticateWorker(ctx, env, original)
		if !ok {
			return ctx, "", false
		}
		identity, ok := actorCtx.Value(workerIdentityKey{}).(string)
		if !ok || identity != actorID || workerScopedRequestID(identity, original) != fileID {
			return ctx, "", false
		}
		return actorCtx, original, true
	}
	if env.Request.RequestID != "" && env.Request.RequestID != fileID {
		return ctx, "", false
	}
	authorizedCtx, ok := auth.authenticate(ctx, env, fileID)
	if !ok {
		return ctx, "", false
	}
	return authorizedCtx, fileID, true
}

func requestID(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, "req-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, ".json")
	if !ok {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	return id, err == nil && parsed.String() == id
}

// serveMailboxDurable serves the stable mailbox of one task.
func serveMailboxDurable(ctx context.Context, dir string, auth taskAuthorization, dispatch func(context.Context, string, Request) (Response, error)) error {
	root, err := openMailbox(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	ctx, shutdown := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { shutdown(); wg.Wait() }()
	if err := writeAtomic(root, heartbeatName, nil); err != nil {
		return err
	}
	ticker := time.NewTicker(mailboxPoll)
	defer ticker.Stop()
	heartbeat := time.NewTicker(mailboxHeartbeat)
	defer heartbeat.Stop()
	active := make(map[string]context.CancelFunc)
	// Durable mode: the journal-backed gate deduplicates, so no seen map
	// here — a re-polled request ID after a lost response still gets its
	// stored reply instead of being swallowed.
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeat.C:
			if err := writeAtomic(root, heartbeatName, nil); err != nil {
				return err
			}
		case <-ticker.C:
			for claim, cancel := range active {
				// Removing the claim cancels the client request.
				if _, err := root.Lstat(claim); errors.Is(err, os.ErrNotExist) {
					cancel()
					delete(active, claim)
				}
			}
			entries, err := fs.ReadDir(root.FS(), ".")
			if err != nil {
				return err
			}
			for _, entry := range entries {
				id, ok := requestID(entry.Name())
				if !ok || ctx.Err() != nil {
					continue
				}
				request, claim, reply := fileNames(id)
				if _, err := root.Lstat(claim); err == nil {
					// An active claim already owns this ID; never overwrite
					// it with a same-ID queued copy.
					_ = root.Remove(request)
					continue
				}
				if err := root.Rename(request, claim); err != nil {
					continue
				}
				requestCtx, cancel := context.WithCancel(ctx)
				active[claim] = cancel
				wg.Go(func() {
					defer cancel()
					if handleClaim(requestCtx, root, claim, reply, auth, dispatch) {
						_ = root.Remove(claim)
					}
					// An unresponded stable claim keeps its claimed name so
					// a successor registration reclaims it via reclaimMailbox.
				})
			}
		}
	}
}

// reclaimMailbox recovers claimed requests left by a crashed predecessor
// of a stable mailbox: each claimed-<uuid>.json is moved back to its req-
// name exactly once, preserving the durable journal semantics. Replies
// and the heartbeat are left untouched so a same-ID retry still finds its
// stored response.
func reclaimMailbox(dir string, auth taskAuthorization) error {
	root, err := openMailbox(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, ok := claimID(entry.Name())
		if !ok {
			continue
		}
		claim := entry.Name()
		data, err := readRegular(root, claim, requestFileMax)
		if err != nil {
			// Unreadable claimed entry: drop it rather than loop forever.
			_ = root.Remove(claim)
			continue
		}
		var env requestEnvelope
		if json.Unmarshal(data, &env) != nil {
			_ = root.Remove(claim)
			continue
		}
		// Authentication precedes any reclaim decision, and an
		// unauthenticated claim can never be served under any identity.
		if _, _, ok := authenticateMailboxClaim(context.Background(), env, id, auth); !ok {
			_ = root.Remove(claim)
			continue
		}
		request, _, _ := fileNames(id)
		if _, err := root.Lstat(request); err == nil {
			// A queued twin with the same ID arrived while the claim was
			// unanswered. The claim predates it and carries the payload the
			// crashed predecessor accepted, so the claim wins and the queued
			// substitute is dropped rather than served instead.
			_ = root.Remove(request)
		}
		if err := root.Rename(claim, request); err != nil {
			return err
		}
	}
	return nil
}

// claimID derives the strict request UUID from a claimed request file
// name, supporting baseline envelopes that carry no request_id field.
func claimID(claim string) (string, bool) {
	id, ok := strings.CutPrefix(claim, "claimed-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, ".json")
	if !ok {
		return "", false
	}
	return id, isRequestID(id)
}

// A single task scanner owns claims. Completed IDs stay seen until the task
// endpoint closes, so a recreated request cannot run a command a second time.
func serveMailbox(ctx context.Context, dir string, auth taskAuthorization, dispatch func(context.Context, string, Request) (Response, error)) error {
	root, err := openMailbox(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	ctx, shutdown := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { shutdown(); wg.Wait() }()
	if err := writeAtomic(root, heartbeatName, nil); err != nil {
		return err
	}
	ticker := time.NewTicker(mailboxPoll)
	defer ticker.Stop()
	heartbeat := time.NewTicker(mailboxHeartbeat)
	defer heartbeat.Stop()
	seen := make(map[string]struct{})
	active := make(map[string]context.CancelFunc)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeat.C:
			if err := writeAtomic(root, heartbeatName, nil); err != nil {
				return err
			}
		case <-ticker.C:
			for claim, cancel := range active {
				// Removing the claim cancels the client request.
				if _, err := root.Lstat(claim); errors.Is(err, os.ErrNotExist) {
					cancel()
					delete(active, claim)
				}
			}
			entries, err := fs.ReadDir(root.FS(), ".")
			if err != nil {
				return err
			}
			for _, entry := range entries {
				id, ok := requestID(entry.Name())
				if !ok || ctx.Err() != nil {
					continue
				}
				request, claim, reply := fileNames(id)
				if _, ok := seen[id]; ok {
					_ = root.Remove(request)
					continue
				}
				if err := root.Rename(request, claim); err != nil {
					continue
				}
				seen[id] = struct{}{}
				requestCtx, cancel := context.WithCancel(ctx)
				active[claim] = cancel
				wg.Go(func() {
					defer cancel()
					// Legacy behavior stays: the claim is always removed.
					defer root.Remove(claim)
					handleClaim(requestCtx, root, claim, reply, auth, dispatch)
				})
			}
		}
	}
}

// handleClaim serves one claimed request and reports whether the reply was
// delivered. A false return leaves a stable claim in place for the reclaim
// path after restart.
func handleClaim(ctx context.Context, root *os.Root, claim, reply string, auth taskAuthorization, dispatch func(context.Context, string, Request) (Response, error)) bool {
	id, valid := claimID(claim)
	data, err := readRegular(root, claim, requestFileMax)
	var env requestEnvelope
	if err == nil {
		if err = json.Unmarshal(data, &env); err != nil {
			err = errors.New("worker request is not valid JSON")
		}
	}
	// Authentication precedes any journal inspection or dispatch, and
	// error messages never expose the worker context token. Worker talk/team
	// claims dispatch under their original request ID, not the scoped file ID.
	dispatchID := id
	if err == nil {
		var authorized bool
		ctx, dispatchID, authorized = authenticateMailboxClaim(ctx, env, id, auth)
		if !authorized {
			err = errUnauthorized
		}
	}
	if err == nil && !valid {
		err = errors.New("worker request id must be a UUID")
	}
	var response Response
	if err == nil && ctx.Err() == nil {
		response, err = dispatch(ctx, dispatchID, env.Request)
	}
	if err != nil {
		response = Response{Error: redactToken(err.Error(), auth.lead)}
	}
	if _, err := root.Lstat(claim); err != nil || ctx.Err() != nil {
		return false
	}
	data, err = json.Marshal(response)
	if err != nil || len(data) > maxResponseBytes {
		data = []byte(`{"error":"worker response exceeds the transport limit; request fewer log entries"}`)
	}
	return writeAtomic(root, reply, data) == nil
}

func writeAtomic(root *os.Root, name string, data []byte) error {
	tmp := ".tmp-" + uuid.NewString()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	n, writeErr := file.Write(data)
	if n != len(data) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

func readRegular(root *os.Root, name string, limit int64) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("worker mailbox entry is not a private regular file")
	}
	file, err := sysproc.OpenReadNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, info) || !info.Mode().IsRegular() || !sysproc.HasSingleLink(info) {
		return nil, errors.New("worker mailbox entry is not a private regular file")
	}
	if info.Size() > limit {
		return nil, errors.New("worker mailbox entry exceeds the byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("worker mailbox entry exceeds the byte limit")
	}
	return data, err
}
