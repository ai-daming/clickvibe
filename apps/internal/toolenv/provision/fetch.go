// Official-source HTTP fetching: one policy check, one shared deadline,
// and a finite number of GET attempts that retry only transient network
// and response failures. Cancellation, source-policy refusals, byte-limit
// violations, deterministic HTTP client errors and disk errors are never
// retried, and the body is always streamed with bounded memory so a large
// distribution never has to fit in the process at once.
package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
)

// maxFetchAttempts bounds how many times one official GET may be retried
// for transient failures. All attempts share one downloadTimeout deadline:
// retrying can never extend the overall wait beyond that bound.
const maxFetchAttempts = 3

// retryableError marks a failure a later GET attempt may clear (a short
// network or 5xx/429 hiccup). Errors without this marker are final.
type retryableError struct{ err error }

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

// transientFetchErr tags err as a transient network/response failure.
func transientFetchErr(err error) error {
	return &retryableError{err: err}
}

// newHTTPClient is the transport seam; fault-injection tests pin a client
// here to exercise retry and termination without any real network.
var newHTTPClient = restrictedClient

// retryOfficialGet performs one official GET workflow. The URL policy is
// checked once and its refusal is final; run is then attempted at most
// maxFetchAttempts times inside a single shared downloadTimeout deadline,
// and only when the previous attempt failed with a transient error.
func retryOfficialGet(ctx context.Context, urlStr string, allowed map[string]bool, run func(ctx context.Context, client *http.Client) error) error {
	if err := checkSourcePolicy(urlStr, allowed); err != nil {
		return err // source policy is deterministic: never retried
	}
	dctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	client := newHTTPClient(allowed)
	var lastErr error
	for attempt := 1; attempt <= maxFetchAttempts; attempt++ {
		if err := dctx.Err(); err != nil {
			// The shared deadline or the caller's cancellation ends the
			// whole workflow, including any retry plan.
			return fmt.Errorf("download %s: stopped before attempt %d/%d: %w", urlStr, attempt, maxFetchAttempts, err)
		}
		err := run(dctx, client)
		if err == nil {
			return nil
		}
		if !isTransientFetchError(err) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("download %s: %d attempts all failed with transient errors, last: %w", urlStr, maxFetchAttempts, lastErr)
}

// isTransientFetchError reports whether err is a retryable transient
// failure. A spent shared deadline or a caller cancellation is not: the
// loop's deadline check surfaces those as a concrete stop.
func isTransientFetchError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var r *retryableError
	return errors.As(err, &r)
}

// checkSourcePolicy refuses every URL that is not an https GET on one of
// the pinned official hosts. This is a deterministic refusal and happens
// before any network activity.
func checkSourcePolicy(urlStr string, allowed map[string]bool) error {
	u, err := url.Parse(urlStr)
	if err != nil || u.Scheme != "https" || !allowed[u.Hostname()] {
		return fmt.Errorf("refusing non-official source %q", urlStr)
	}
	return nil
}

// fetchLimited downloads url from a pinned official source into memory,
// bounded by limit bytes. Used for small documents (checksum listings)
// with their own tight byte bound; the artifact itself is streamed to a
// file by fetchHTTP instead.
func fetchLimited(ctx context.Context, urlStr string, allowed map[string]bool, limit int64) ([]byte, error) {
	var data []byte
	err := retryOfficialGet(ctx, urlStr, allowed, func(ctx context.Context, client *http.Client) error {
		b, err := fetchOnceBytes(ctx, client, urlStr, limit)
		if err != nil {
			return err
		}
		data = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

// fetchOnceBytes performs one GET attempt into memory.
func fetchOnceBytes(ctx context.Context, client *http.Client, urlStr string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, fmt.Errorf("build request for %s: %w", urlStr, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fetchTransportError(urlStr, err)
	}
	defer resp.Body.Close()
	if err := checkResponseStatus(urlStr, resp); err != nil {
		return nil, err
	}
	var buf []byte
	_, err = copyBounded(&byteWriter{buf: &buf}, resp.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", urlStr, err)
	}
	return buf, nil
}

// byteWriter adapts a []byte buffer to io.Writer so copyBounded's
// read/write error split applies to the in-memory case too.
type byteWriter struct{ buf *[]byte }

func (w *byteWriter) Write(p []byte) (int, error) {
	*w.buf = append(*w.buf, p...)
	return len(p), nil
}

// fetchOnceToFile performs one GET attempt, streaming the response body
// straight into dest (created empty first, so a retry after a transient
// failure always starts from an empty file and memory use stays bounded
// by the copy buffer, never by the artifact size).
func fetchOnceToFile(ctx context.Context, client *http.Client, urlStr, dest string, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return fmt.Errorf("build request for %s: %w", urlStr, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fetchTransportError(urlStr, err)
	}
	defer resp.Body.Close()
	if err := checkResponseStatus(urlStr, resp); err != nil {
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("stage downloaded archive %s: %w", urlStr, err) // disk error: never retried
	}
	_, err = copyBounded(f, resp.Body, limit)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dest) // never leave a partial staging file behind
		return fmt.Errorf("download %s: %w", urlStr, err)
	}
	return nil
}

// fetchTransportError classifies a client.Do failure. A redirect leaving
// the official hosts is a policy refusal, a cancelled or spent context is
// a stop, anything else is a transient network hiccup.
func fetchTransportError(urlStr string, err error) error {
	if errors.Is(err, redirectHostError) {
		return fmt.Errorf("download %s: %w", urlStr, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("download %s: %w", urlStr, err)
	}
	return fmt.Errorf("download %s: %w", urlStr, transientFetchErr(err))
}

// checkResponseStatus maps the response status to retry behaviour: a
// server-side hiccup (5xx) or rate limiting (429) is transient, every
// other non-200 status is a deterministic refusal.
func checkResponseStatus(urlStr string, resp *http.Response) error {
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("download %s: %w", urlStr, transientFetchErr(fmt.Errorf("unexpected status %s", resp.Status)))
	}
	return fmt.Errorf("download %s: unexpected status %s", urlStr, resp.Status)
}

// copyBounded streams r into w with a fixed buffer, refusing more than
// limit bytes. A read failure on r is a transient network error; a write
// failure on w (disk) is final.
func copyBounded(w io.Writer, r io.Reader, limit int64) (int64, error) {
	buf := make([]byte, 64<<10)
	lr := io.LimitReader(r, limit+1)
	var written int64
	for {
		n, rerr := lr.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return written, werr
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return written, transientFetchErr(rerr)
		}
	}
	if written > limit {
		return written, fmt.Errorf("exceeds %d byte limit, refusing", limit)
	}
	return written, nil
}
