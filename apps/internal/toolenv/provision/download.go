// Controlled HTTP transport for official downloads: HTTPS only, every
// redirect must stay on the pinned origin's official hosts, response
// headers must arrive within a concrete deadline, and the body is limited
// by the caller. Ambient proxies are bypassed so a task-controlled proxy
// can never steer an official download.
package provision

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// redirectHostError marks a redirect that leaves the official hosts; it
// is never followed.
var redirectHostError = errors.New("redirect leaves the official distribution hosts")

// restrictedClient builds an HTTP client whose redirects may only touch
// hosts in allowed (https only, enforced on every hop), with concrete
// network timeouts.
//
// No http.Client.Timeout is set on purpose: Client.Timeout is a wall-clock
// bound covering the whole exchange including body reads, and a slow but
// steadily progressing download (a large distribution on a slow link) would
// be cut off even though it honours the caller's deadline. The overall
// duration of every attempt is bounded instead by the shared downloadTimeout
// deadline passed in the request context; the stage timeouts below still end
// a connection that stalls before or at the response headers.
func restrictedClient(allowed map[string]bool) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil, // never route official downloads through ambient proxies
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   30 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			MaxIdleConns:          2,
			IdleConnTimeout:       time.Minute,
		},
		CheckRedirect: redirectChecker(allowed),
	}
}

// redirectChecker is the per-hop redirect policy: https only, official
// hosts only, at most 4 hops.
func redirectChecker(allowed map[string]bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || !allowed[req.URL.Hostname()] {
			return fmt.Errorf("%w: https://%s%s", redirectHostError, req.URL.Hostname(), req.URL.Path)
		}
		if len(via) >= 4 {
			return errors.New("stopped after 4 redirects")
		}
		return nil
	}
}
