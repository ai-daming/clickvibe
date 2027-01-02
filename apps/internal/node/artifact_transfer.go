package node

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	pendingArtifactSuffix = ".artifact"
	// privatePendingSuffix names a private-ingress pending entry so a
	// Runner rolled back to a release without the selection extension —
	// whose legacy filter only matches "pending-*" names ending in
	// ".json" or ".artifact" — can never enumerate it and submit its
	// ordinary-kind event bytes to the ordinary ingress, where an old
	// Server would publish them to ordinary readers. The suffix therefore
	// must not end in either legacy-accepted suffix. Recovery and the
	// drain on this Runner match it explicitly (pendingEntry); the entry
	// is retained under the private retention semantics either way.
	privatePendingSuffix = ".artifact.private"
	artifactUploaded     = "uploaded"
	artifactPrivate      = "private"
)

// oldPeerKindDiagnostic is the exact pre-write rejection a Server without
// the selection extension answers for an unknown artifact kind. A private
// upload that draws it has proven the peer cannot accept the private
// ingress; nothing narrower (status alone) and nothing broader (any 400)
// may stand in for it.
const oldPeerKindDiagnostic = "invalid artifact kind, digest or reference"

// privateTransport reports the pending entry's durable private-ingress
// marker: an empty regular file, exactly like the uploaded receipt. A
// foreign or unreadable shape is never a private transfer.
func privateTransport(entry string) bool {
	fi, err := os.Lstat(filepath.Join(entry, artifactPrivate))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == 0
}

func pendingEntry(name string) bool {
	if !strings.HasPrefix(name, "pending-") {
		return false
	}
	return strings.HasSuffix(name, ".json") ||
		strings.HasSuffix(name, pendingArtifactSuffix) ||
		strings.HasSuffix(name, privatePendingSuffix)
}

// pendingPublish reports whether a pending entry is a managed publish
// directory: an artifact upload under the ordinary or the private suffix.
func pendingPublish(name string) bool {
	return strings.HasSuffix(name, pendingArtifactSuffix) || strings.HasSuffix(name, privatePendingSuffix)
}

func (c *Client) ArchiveArtifact(ctx context.Context, ev p.Event, src io.Reader, known string) (string, error) {
	c.logs.Lock()
	defer c.logs.Unlock()
	if ev.Session == "" {
		ev.Session = p.RunSession(c.key)
	}
	digest, err := spoolArtifact(ctx, c.dir, ev, src, known)
	if err == nil && digest != known {
		err = c.tryLogs(ctx)
	}
	return digest, c.localFailure(err)
}

func (c *Client) localFailure(err error) error {
	if err == nil || errors.Is(err, ErrRevoked) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var response *serverFailure
	if errors.As(err, &response) {
		// Preserve LogValue, which deliberately keeps only the status.
		return response
	}
	var unsupported errPrivateUnsupported
	if errors.As(err, &unsupported) {
		// The typed old-peer fact must survive sanitization: the fixed text
		// "artifact transfer: HTTP 400" carries no path, token or body.
		return unsupported
	}
	msg := err.Error()
	if c.dir != "" {
		msg = strings.ReplaceAll(msg, c.dir, "[runtime]")
	}
	if validClaimName(c.key) {
		msg = strings.ReplaceAll(msg, c.key, "[redacted]")
	}
	return errors.New(cleanFailure(msg, c.token))
}

// A publish enters the queue in one rename. Recovery can only see the
// event and its complete payload together, even after a process kill.
func spoolArtifact(ctx context.Context, dir string, ev p.Event, src io.Reader, known string) (string, error) {
	if ev.ID == "" || (ev.Kind != "artifact" && ev.Kind != p.OriginalKind) {
		return "", errors.New("invalid artifact event")
	}
	lock, tmp, err := tempwrite.Create(dir, tempwrite.DirPrefix)
	if err != nil {
		return "", err
	}
	defer func() { tempwrite.Note(tempwrite.Finish(lock, tmp)) }()
	entry := filepath.Join(tmp, tempwrite.PayloadName)
	if err := os.Mkdir(entry, 0700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(entry, "content"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(ctxReader{ctx, src}, p.MaxArtifactBytes+1))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if n > p.MaxArtifactBytes || (n == 0 && ev.Kind == p.OriginalKind) {
		return "", errors.New("artifact outside size bounds")
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if digest == known {
		return digest, nil
	}
	ev.To = digest
	if ev.Kind == p.OriginalKind {
		ev.Text = p.OriginalRel(digest)
	}
	if ev.Private && ev.Kind == p.OriginalKind {
		// #1194: a durable transport marker inside the pending entry. The
		// event JSON never carries the hint (Private is json:"-"), so the
		// marker is what survives a crash and lets recovery replay the
		// same private ingress instead of downgrading to the public one.
		if err := os.WriteFile(filepath.Join(entry, artifactPrivate), nil, 0600); err != nil {
			return "", err
		}
	}
	if ev.Time == "" {
		ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := store(filepath.Join(entry, "event.json"), ev); err != nil {
		return "", err
	}
	// The temporary name contributes uniqueness even if the wall clock
	// moves. A private entry carries the private pending suffix, so a
	// rolled-back Runner's legacy scanner never enumerates it and its
	// bytes can never ride the ordinary ingress toward an old Server.
	suffix := pendingArtifactSuffix
	if ev.Private && ev.Kind == p.OriginalKind {
		suffix = privatePendingSuffix
	}
	pending := fmt.Sprintf("pending-%020d-%s%s", time.Now().UnixNano(), filepath.Base(tmp), suffix)
	return digest, os.Rename(entry, filepath.Join(dir, pending))
}

type transferRetry struct{ error }

// errPrivateUnsupported is the typed fact that the peer rejected the private
// original ingress kind with 400 before staging any byte: only a Server
// without the selection extension (#1194) — or one rolled back — answers
// this well-formed request that way. It downgrades the negotiated capability
// so the entry is retained locally per the private retention semantics and
// the drain continues with the ordinary work; it is never a permanent
// refusal of the entry itself.
type errPrivateUnsupported struct{ error }

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func (c *Client) uploadArtifact(ctx context.Context, ev p.Event, entry string, wait bool) error {
	receipt := filepath.Join(entry, artifactUploaded)
	if fi, err := os.Lstat(receipt); err == nil {
		if fi.Mode().IsRegular() && fi.Size() == 0 {
			return nil
		}
		return errors.New("invalid pending upload receipt")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	kind := ev.Kind
	if privateTransport(entry) {
		// #1194: the durable pending-entry marker (written from the
		// producer's Private hint at spool time) selects the private
		// ingress kind on the wire. The logged event keeps its ordinary
		// original kind; an old Server rejects this kind before writing.
		kind = p.OriginalPrivateKind
	}
	q := url.Values{"kind": {kind}, "digest": {ev.To}, "event": {ev.ID}, "path": {ev.Text}}
	if err := c.transferArtifact(ctx, http.MethodPut, q, filepath.Join(entry, "content"), nil, wait); err != nil {
		return err
	}
	return tempwrite.Save(receipt, entry, 0600, func(io.Writer) error { return nil })
}

func (c *Client) FetchArtifact(ctx context.Context, kind, digest string, dst io.Writer) error {
	return c.transferArtifact(ctx, http.MethodGet, url.Values{"kind": {kind}, "digest": {digest}}, "", dst, false)
}

func (c *Client) ListArchivedArtifacts(ctx context.Context, query p.ArchivedArtifactQuery) (p.ArchivedArtifactPage, error) {
	var page p.ArchivedArtifactPage
	err := c.send(ctx, "artifacts", query, &page, false)
	var failure *serverFailure
	if errors.As(err, &failure) && failure.status == http.StatusNotFound {
		return page, errors.New("the Server does not support archived artifact discovery")
	}
	return page, err
}

func (c *Client) FetchArchivedArtifact(ctx context.Context, ref string, dst io.Writer) error {
	if !p.ArtifactDigest(ref) {
		return errors.New("invalid archive reference")
	}
	return c.transferArtifact(ctx, http.MethodGet, url.Values{"kind": {"artifact"}, "ref": {ref}}, "", dst, false)
}

func (c *Client) transferArtifact(ctx context.Context, method string, q url.Values, path string, dst io.Writer, wait bool) error {
	if !p.ArtifactDigest(q.Get("digest")) && !(method == http.MethodGet && p.ArtifactDigest(q.Get("ref"))) {
		return errors.New("invalid artifact digest")
	}
	ctx, cancel := context.WithTimeout(ctx, p.ArtifactTimeout)
	defer cancel()
	renewed := false
	for delay := 100 * time.Millisecond; ; delay = min(delay*2, time.Second) {
		err := c.artifactOnce(ctx, method, q, path, dst)
		if errors.Is(err, errLeaseExpired) && !renewed {
			if err := c.tick(ctx); err != nil {
				return err
			}
			renewed = true
			continue
		}
		var retry transferRetry
		if !wait || !errors.As(err, &retry) {
			return c.localFailure(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}

}

func (c *Client) artifactOnce(ctx context.Context, method string, q url.Values, path string, dst io.Writer) error {
	var body io.Reader
	var size int64
	if path != "" {
		f, st, err := openLocalArtifact(path)
		if err != nil {
			return err
		}
		defer f.Close()
		body, size = f, st.Size()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.server+"/api/v1/exec/artifact?"+q.Encode(), body)
	if err != nil {
		return errors.New("create artifact request")
	}
	req.ContentLength = size
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-ClickVibe-Claim", c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error includes the whole request URL, including the artifact name.
		return transferRetry{fmt.Errorf("artifact transfer: %w", errors.Unwrap(err))}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		if resp.Header.Get("X-ClickVibe-Lease-Expired") == "1" {
			return errLeaseExpired
		}
		return ErrRevoked
	}
	if resp.StatusCode != http.StatusOK {
		if method == http.MethodGet {
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				return errors.New("archived artifact read is unauthorized for this claim")
			case http.StatusNotFound:
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 128))
				if strings.TrimSpace(string(body)) == "shared archive reference not found in this claim" {
					return errors.New("shared archive reference not found in this claim")
				}
				return errors.New("archived artifact file missing")
			case http.StatusGone:
				return errors.New("archived artifact expired")
			case http.StatusUnprocessableEntity:
				return errors.New("archived artifact is corrupt or failed digest verification")
			}
		}
		err := fmt.Errorf("artifact transfer: HTTP %d", resp.StatusCode)
		if method == http.MethodPut && q.Get("kind") == p.OriginalPrivateKind && resp.StatusCode == http.StatusBadRequest {
			// #1194: only a definitive old-peer rejection downgrades the
			// negotiated capability. A Server without the selection
			// extension validates the kind strictly and answers this exact
			// diagnostic before staging any byte; a well-formed private
			// upload can never draw that diagnostic from a current Server
			// (it accepts the private kind), so the exact match is the
			// old-peer fact. Any other 400 — a malformed request, a
			// different identity diagnostic — stays a plain failure: the
			// capability is unchanged and the entry keeps its retained
			// evidence durably pending.
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			if strings.TrimSpace(string(body)) == oldPeerKindDiagnostic {
				return errPrivateUnsupported{err}
			}
		}
		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
			return transferRetry{err}
		}
		return err
	}
	if dst == nil {
		return nil
	}
	digest := q.Get("digest")
	if q.Get("ref") != "" {
		digest = resp.Header.Get(p.ArtifactDigestHeader)
		if !p.ArtifactDigest(digest) {
			return errors.New("archived artifact response is missing a valid content digest")
		}
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, p.MaxArtifactBytes+1))
	if err != nil {
		return err
	}
	if n > p.MaxArtifactBytes || fmt.Sprintf("%x", h.Sum(nil)) != digest {
		return errors.New("downloaded artifact failed size or digest verification")
	}
	return nil
}

func removePendingArtifact(dir, path string) error {
	lock, tmp, err := tempwrite.Create(dir, tempwrite.DirPrefix)
	if err != nil {
		return err
	}
	defer func() { tempwrite.Note(tempwrite.Finish(lock, tmp)) }()
	return os.Rename(path, filepath.Join(tmp, tempwrite.PayloadName))
}

// permanentRefusal reports a refusal the Server states is final for this
// entry: the claim is revoked (ErrRevoked), or the event ID collides with
// a different stored event — the archive endpoint answers the exact 422
// diagnostic "event ID conflict" and nothing else. Either way retrying
// can never succeed, so the entry may leave the retry queue. Every other
// failure — transport errors, 5xx, timeouts, any other diagnostic — stays
// transient and keeps its entry durably pending.
func permanentRefusal(err error) bool {
	if errors.Is(err, ErrRevoked) {
		return true
	}
	var sf *serverFailure
	return errors.As(err, &sf) && sf.eventIDConflict
}

// refusalReason is the fixed, sanitized fact behind a permanent refusal,
// for the retirement log: a pending entry's own name may carry arbitrary
// tokens, and a server body never belongs in a process log, so only the
// typed fact is named.
func refusalReason(err error) string {
	if errors.Is(err, ErrRevoked) {
		return "claim revoked"
	}
	var sf *serverFailure
	if errors.As(err, &sf) && sf.eventIDConflict {
		return "event ID conflict"
	}
	return "permanent server refusal"
}

// retirePendingEntry moves one permanently refused entry out of the retry
// queue. A plain entry is a single file; a publish entry is a managed
// directory whose atomic rename keeps a crash from leaving a half-retired
// publish behind.
func retirePendingEntry(dir, path string, publish bool) error {
	if publish {
		return removePendingArtifact(dir, path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
