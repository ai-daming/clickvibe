# ClickVibe Web Console

The console serves the ClickVibe Daemon's node snapshot and live connection status. Tasks, Attention, Settings and Stats are placeholder routes available by direct URL. The layout uses a desktop sidebar and a fixed four-tab bar below 640px.

## Development

Use Node.js 22.13 or newer and pnpm 11.21.0. From the repository root:

```sh
pnpm --dir apps/web-console install --frozen-lockfile
pnpm --dir apps/web-console dev
pnpm --dir apps/web-console typecheck
pnpm --dir apps/web-console test
pnpm --dir apps/web-console check
pnpm --dir apps/web-console build
```

Vite proxies `/api/v1` to `http://127.0.0.1:7857` in development. Set `CLICKVIBE_DAEMON_ORIGIN` in the Vite process environment to point to another Daemon. The production bundle uses same-origin requests.

The console verifies the control token with `GET /api/v1/node/info` before saving it in local storage. Reload verifies the stored token again. The console sends the token in the Bearer authorization header for node info and the fetch-based event stream. Signing out or receiving a 401 from the event stream or node query clears the credential and the Query cache, cancelling in-flight requests.

On SSE resync, the console resumes with the supplied cursor in `Last-Event-ID` and refreshes the node snapshot. It marks the cached snapshot as recovering in the desktop status bar, sidebar and Tasks page even when the stream is Live. Transient failures follow the usual 1s and 2s retry delays, then continue with capped backoff until a new snapshot arrives, a terminal failure occurs or the session ends. Repeated resyncs share the active recovery. A terminal snapshot failure leaves the snapshot marked stale with a redacted diagnostic, and a successful snapshot clears the warning.

Vite writes the generated site to `apps/daemon/internal/webui/dist/`. Build it before compiling the Daemon to embed the console. A fresh checkout embeds the tracked fallback page. Run `go test ./...` from `apps/daemon` in either state.

## Browser QA

Install Playwright 1.61.1 and its Chromium as directed in [Browser QA](../../docs/design/browser-qa.md). Set `BROWSER_QA_PLAYWRIGHT_DIR` and run from the repository root:

```sh
pnpm --dir apps/web-console build
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/shell.scenario.json --timeout 1m
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/failures.scenario.json --timeout 1m
```

- **Shell** checks real login against a loopback fixture, exact Bearer GET requests, the node snapshot and live status, layout at 360px, 390px and 1280px, keyboard focus and navigation on all four tabs, direct loads, fresh-document reload with token re-verification, and credential removal on logout. The harness supplies an in-page SSE body so deliberate cancellation does not add a browser network diagnostic.
- **Failures** injects fetch responses at the browser boundary and asserts login 401, 500, malformed and network diagnostics, credential redaction, terminal stream 401, exact int64 resync replay with a visibly refreshed snapshot, and reconnect delay with a resumed event ID. The staged resync-recovery flow logs in on the old node, replays the exact int64 cursor over Bearer, consumes exactly three synthetic node-info 500s whose redacted cause renders (~3s), checks the visibly rendered desktop top bar and sidebar (resized viewport) and the 390px mobile Tasks card with the old node, `Recovering` markers and a Live stream, then releases the fixture gate so the next automatic GET (~4s after the third) returns the new node in place — same Tasks route and document, exact paths and Bearer headers on every GET, exactly one `Last-Event-ID` equal to the int64 cursor, the same two stream calls with a single-chunk silent resume (no further SSE resync), no navigation or user retry, and the browser diagnostic lists stay empty.

Each scenario serves the built files and writes a report and screenshot to a private temporary directory outside Git. The expected console, page and network diagnostic lists are empty in both reports.
