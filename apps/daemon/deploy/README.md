# Deploying the ClickVibe daemon behind an HTTPS reverse proxy

The daemon serves the embedded Web Console and the control API from one loopback listener (`127.0.0.1:7857` by default), so a
whole-site proxy needs one upstream and no path rules. Keep `listen` on loopback in `config.example.json`. Use `Caddyfile.example`
on a private network with reachability restricted outside the proxy, and `cloudflared.example.yml` with Cloudflare Access for a
public hostname. The Feishu bridge dials the daemon loopback directly.

## Build and surface

Build the console and then the daemon from the repository root so the bundle is embedded. A fresh checkout without a console build
embeds the tracked fallback stub.

```sh
pnpm --dir apps/web-console install --frozen-lockfile
pnpm --dir apps/web-console build
go -C apps/daemon build ./cmd/clickvibe-daemon
```

Start the daemon with your config and provide `CLICKVIBE_DAEMON_TOKEN` in the daemon's private service environment.
Machine clients, including the Feishu bridge and the curl example below, continue to use `Authorization: Bearer …`.
Keep credentials out of URLs and query strings.

The daemon serves `/` and deep SPA routes from `index.html` with `Cache-Control: no-cache`, `/favicon.svg`, and hashed
`/assets/...` bundles marked immutable. For a PWA-enabled build, verify that the page links to `/manifest.webmanifest`, that
the manifest returns `200` with valid JSON, and that its icons load from the same origin. The baseline build predates the PWA assets
and returns `404` for the manifest. Keep `/api/` requests out of any service worker's cache. Go uses the OS MIME database, so a host without a
`.webmanifest` registration may serve `text/plain` where `application/manifest+json` is recommended. Verify the JSON parses and
the browser accepts it, and inspect the OS MIME database when the served type is generic. [Console README](../../web-console/README.md)

## Set up the console account

Keep the listener and proxy reachable only by the operator who will set up the first administrator. Open the console through the
restricted HTTPS route, create the administrator, and confirm the cockpit opens before granting broader access. First-run setup
creates the account and signs the administrator in. On subsequent visits, sign in with the daemon account username and password.

The browser uses a same-origin session cookie for API requests and the event stream. HTTPS sessions use a Secure, HttpOnly,
SameSite=Lax cookie. When terminating TLS upstream, configure the trusted proxy to supply `X-Forwarded-Proto: https` and preserve
the browser's original `Host` (including a non-default port). The daemon uses the effective scheme and Host to validate the
origin of browser writes. Keep the direct daemon listener private so clients cannot bypass the proxy.

For offline password recovery, stop the daemon and run the following as the daemon service account with its config file.
The command prompts for the new password without echoing it and revokes all sessions for that account. Use
`clickvibe-daemon user --config /path/to/config.json list` if you need to look up the username. Restart the daemon and sign in
with the new password.

```sh
clickvibe-daemon user --config /path/to/config.json reset-password USERNAME
```

## SSE contract

`GET /api/v1/events/stream` answers `200` with `Content-Type: text/event-stream` and `Cache-Control: no-cache`. It writes
`retry: 3000` immediately and emits a `: keep-alive` comment every 15 seconds while idle. Responses carry `X-Accel-Buffering: no`.
Events hold persistent monotonic IDs, the `Last-Event-ID` request header takes precedence over the `after` query parameter,
and a cursor outside the retention window produces one `event: resync` frame carrying the latest cursor before close.
[Daemon SSE implementation](../internal/api/events.go)

The browser keeps its resume cursor in memory for the current session and reconnects with capped backoff, sending the exact last
ID. IDs persist in the daemon's event store across restarts. If the cursor falls outside the retention window, the browser
adopts the cursor from the resync frame and refreshes its snapshots. On Linux, use `systemctl restart clickvibe-daemon` after
replacing the binary. The old stream closes and the browser connects to the new process. Keep request-header logging disabled
to protect session cookies and machine control tokens. [Hot-upgrade design](../../../docs/design/hot-upgrade.md)

## Option A, standalone Caddy on a private network

`Caddyfile.example` is one HTTPS site block proxying the whole origin. Copy it to `/etc/caddy/Caddyfile`, replace
`console.example.com`, and run `caddy validate --config /etc/caddy/Caddyfile`. For automatic public certificates, point DNS at
Caddy and make ports 80 and 443 reachable for ACME. For a private hostname, configure a certificate operators already trust or
uncomment `tls internal` and install Caddy's root CA on operator devices.
[Caddy automatic HTTPS](https://caddyserver.com/docs/automatic-https)

Caddy flushes `text/event-stream` responses immediately by default. Setting `flush_interval -1` would additionally keep proxying
after a client disconnects, so the file sets no flush, buffer or whole-response timeout and omits `encode` and `cache`. The
transport turns compression off and strips the incoming `Accept-Encoding`, keeping the upstream hop identity. `Cookie`, `Authorization` and
`Last-Event-ID` pass through unchanged, and the daemon's `X-Accel-Buffering: no` response header passes back.
[Caddy reverse_proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)

Caddy performs no authentication of its own. Restrict network reachability before starting it with
`caddy run --config /etc/caddy/Caddyfile`. For internet access, use the Tunnel plus Access option below. For private access
directly from a tailnet, `tailscale serve --bg --https=443 http://127.0.0.1:7857` serves the daemon over tailnet HTTPS.
Use your tailnet policy to limit access to the operator group. Each authenticated API endpoint returns `401`
JSON without a valid daemon session cookie or machine Bearer token.
[tailscale serve](https://tailscale.com/docs/reference/tailscale-cli/serve)

## Option B, Cloudflare Tunnel with Access

Work in this order. Run `cloudflared tunnel login`, then `cloudflared tunnel create clickvibe-console`, which prints the UUID and
writes the credentials JSON. Install that file for the cloudflared service account with owner-only permissions, copy the template
to `/etc/cloudflared/config.yml`, and substitute the hostname, UUID and credentials path. Define the Access application, its allow
policy and the edge rules below before publishing DNS. Validate the ingress, create the DNS route, and start the connector.
[Locally managed tunnel setup](https://developers.cloudflare.com/tunnel/features/locally-managed-tunnels/create-local-tunnel/)

```sh
cloudflared tunnel --config /etc/cloudflared/config.yml ingress validate
cloudflared tunnel --config /etc/cloudflared/config.yml ingress rule https://console.example.com
cloudflared tunnel route dns clickvibe-console console.example.com
cloudflared tunnel --config /etc/cloudflared/config.yml run clickvibe-console
```

`cloudflared.example.yml` holds one named tunnel, one loopback origin and a final `http_status:404` catch-all. cloudflared flushes
responses carrying `Content-Type: text/event-stream` live, so the file has no buffering or deadline settings, and it performs no
header rewrites, so `Cookie`, `Authorization` and `Last-Event-ID` reach the daemon unchanged. The whole `originRequest.access` block is
commented out with quoted placeholders. After creating the Access application, you can uncomment that block and fill in its
team name and AUD tag. The connector then validates `Cf-Access-Jwt-Assertion` before forwarding a request.
[Origin parameters](https://developers.cloudflare.com/tunnel/reference/origin-parameters/)

Create one self-hosted Access application for the whole host with a blank path, under Access controls > Applications > Create new
application > Self-hosted and private > Add public hostname. The blank path covers UI routes, static assets, the manifest and
`/api/v1` alike. The single allow policy includes the operator emails or one narrow identity provider group. Add no Bypass policy,
no looser overlapping application and no alternative public route to the same daemon. Cloudflare Access controls entry to the
hostname. Once admitted, operators still sign in to the daemon account, which issues its own session cookie.
[Self-hosted public app](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/self-hosted-public-app/),
[Application paths](https://developers.cloudflare.com/cloudflare-one/access-controls/policies/app-paths/)

The zone serves the hostname with an active Cloudflare edge certificate and a hostname-scoped HTTP-to-HTTPS redirect, or zone-wide
Always Use HTTPS when that is intended for the whole zone.
[Enforce HTTPS](https://developers.cloudflare.com/ssl/edge-certificates/encrypt-visitor-traffic/)

Three zone rules complete the edge. Create a Configuration Rule for the exact stream path (`http.host eq "console.example.com" and
http.request.uri.path eq "/api/v1/events/stream"`) setting Response Body Buffering to None (`response_body_buffering none`), which
streams the body without edge response inspection on that path. Create a Compression Rule with the same expression and choose
Disable compression. Create a Cache Rule for `(http.host eq "console.example.com" and starts_with(http.request.uri.path, "/api/"))` with cache
eligibility set to Bypass. Add no Workers, no response transforms and no whole-response deadline on this hostname, and no extra
compressor, because Cloudflare negotiates `Accept-Encoding` toward the origin while the daemon serves the stream uncompressed.
[Configuration Rules settings](https://developers.cloudflare.com/rules/configuration-rules/settings/)
[response body inspection](https://developers.cloudflare.com/rules/configuration-rules/response-body-inspection/)
[Compression Rules settings](https://developers.cloudflare.com/rules/compression-rules/settings/)
[Cache Rules settings](https://developers.cloudflare.com/cache/how-to/cache-rules/settings/)

Cloudflare removes `X-Accel-Buffering` from responses before the visitor sees them. Keep the daemon sending the header and keep
Caddy forwarding it, and never configure Cloudflare to re-add it. Verify the header on the origin hop locally and judge streaming
at the edge by frame timing.
[HTTP headers](https://developers.cloudflare.com/fundamentals/reference/http-headers/)

## Edge limits and continuity

At the CDN layer the documented defaults are a Proxy Read Timeout of 125 seconds answered with `524`, a Proxy Write Timeout of 30
seconds answered with `524`, and an idle timeout of 900 seconds for reusable origin connections. The daemon's 15 second heartbeat
keeps periodic traffic on idle streams. Edge limits and tunnel or daemon restarts can end a stream at any time, so continuity
rests on the client's capped-backoff reconnect carrying the in-memory cursor, and on snapshot resync outside retention.
[connection limits](https://developers.cloudflare.com/fundamentals/reference/connection-limits/)

## Verification checklist

Use the browser with its Access session for edge checks. In a fresh private session without credentials, visit `/`, the manifest
path, a hashed asset, `/api/v1/node/info` and the stream on the public hostname. Expect an Access sign-in redirect before
authentication and an Access denial for a signed-in identity excluded by the allow policy.
After an allowed Access sign-in, open the console and sign in to the daemon account. Before daemon sign-in, protected endpoints
return `401` JSON for requests without a machine Bearer token. After daemon sign-in, confirm the cockpit loads and the stream
becomes Live.

Confirm the same paths with unauthenticated status-only curl, with no cookies and no redirect following.

```sh
for path in / /manifest.webmanifest /favicon.svg /api/v1/node/info /api/v1/events/stream; do
  curl -qsS --max-time 10 -o /dev/null -w "%{http_code} $path\n" "https://console.example.com$path"
done
```

Inspect the stream in browser DevTools during a legitimate session without exporting HAR archives or header dumps. The Bearer
sample below targets a standalone trusted Caddy route, so substitute its hostname. Enter the token with `read -rs` and pipe the
header into `curl`, then `unset TOKEN`, so the token never appears in a URL, argument list or environment.

```bash
unset TOKEN
read -rs TOKEN
printf 'Authorization: Bearer %s\n' "$TOKEN" | curl -qsSN -H @- \
  https://caddy.example.internal/api/v1/events/stream
unset TOKEN
```

Confirm `Content-Type: text/event-stream`, no `Content-Encoding`, and no edge cache hit. Look for `retry: 3000` before any event,
followed by a `: keep-alive` comment every 15 seconds while idle. After receiving an event in the browser, restart the daemon with
the console still open. Check that the old request ends, that the new request sends the exact last received ID in `Last-Event-ID`,
and that replay starts after that ID. If the cursor has expired, check for `event: resync` and a refreshed snapshot.
