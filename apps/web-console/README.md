# ClickVibe Web Console

Use the ClickVibe Web Console to monitor node health and live task updates, review the attention queue, manage node capacity and repository overrides, and view delivery and token statistics. Tasks, individual task details, Attention, Settings and Stats support direct URLs. The console uses a desktop sidebar and a fixed four-tab bar below 640px.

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

The console verifies the control token with `GET /api/v1/node/info` before saving it in local storage. Reload verifies the stored token again. The console sends the token in the Bearer authorization header for the node snapshot, the tasks snapshot, the stats windows, the repository configuration and the fetch-based event stream. Signing out or receiving a 401 from the event stream or node query clears the credential and the Query cache, cancelling in-flight requests.

On SSE resync, the console resumes with the supplied cursor in `Last-Event-ID` and refreshes the node snapshot. It marks the cached snapshot as recovering in the desktop status bar, sidebar and Tasks page even when the stream is Live. Transient failures follow the usual 1s and 2s retry delays, then continue with capped backoff until a new snapshot arrives, a terminal failure occurs or the session ends. Repeated resyncs share the active recovery. A terminal snapshot failure leaves the snapshot marked stale with a redacted diagnostic, and a successful snapshot clears the warning.

Vite writes the generated site to `apps/daemon/internal/webui/dist/`. Build it before compiling the Daemon to embed the console. A fresh checkout embeds the tracked fallback page. Run `go test ./...` from `apps/daemon` in either state.

## Browser QA

Install Playwright 1.61.1 and its Chromium as directed in [Browser QA](../../docs/design/browser-qa.md). Set `BROWSER_QA_PLAYWRIGHT_DIR` and run from the repository root:

```sh
pnpm --dir apps/web-console build
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/shell.scenario.json --timeout 1m
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/failures.scenario.json --timeout 1m
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/m2.scenario.json --timeout 1m
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/f4f5.scenario.json --timeout 1m
```

- **Shell** checks real login against a loopback fixture, exact Bearer GET requests for every section it visits (node snapshot, live tasks snapshot, default stats window, selected repository's configuration and the event stream), the node snapshot and live status, layout at 360px, 390px and 1280px, keyboard focus and navigation on all four tabs, direct loads, fresh-document reload with token re-verification, and credential removal on logout. The harness supplies an in-page SSE body so deliberate cancellation does not add a browser network diagnostic.
- **Failures** injects fetch responses at the browser boundary and asserts login 401, 500, malformed and network diagnostics, credential redaction, terminal stream 401, exact int64 resync replay with a visibly refreshed snapshot, and reconnect delay with a resumed event ID. The staged resync-recovery flow logs in on the old node, replays the exact int64 cursor over Bearer, consumes exactly three synthetic node-info 500s whose redacted cause renders (~3s), checks the visibly rendered desktop top bar and sidebar (resized viewport) and the 390px mobile Tasks card with the old node, `Recovering` markers and a Live stream, then releases the fixture gate so the next automatic GET (~4s after the third) returns the new node in place — same Tasks route and document, exact paths and Bearer headers on every GET (including the live tasks snapshot), exactly one `Last-Event-ID` equal to the int64 cursor, the same two stream calls with a single-chunk silent resume (no further SSE resync), no navigation or user retry, and the browser diagnostic lists stay empty.

- **M2** runs the built app at 1280px and 390px against a managed loopback fixture. It verifies live task and partial heartbeat updates, cockpit search and navigation, capacity and backend availability, both Stats windows, stage and task Drain/Undrain, Scan, and Hard Stop.
  - Attention recovery uses a list cursor that tracks fixture state. The test delivers an open frame at the exact list cursor before the desktop commit and after the mobile commit, with detail reads held while checking stream hydration. A retention resync sends the latest cursor and closes the connection. The next request resumes with that exact `Last-Event-ID` and receives no historical open frame. The lost prompt comes from a scoped, flattened task detail response. A later resolution survives stale replay of the open payload.
  - Repository overrides exercise normal saves, the 409 Refresh flow, and draft retention on redacted 400 and 500 errors. The fixture parks one PUT while the console navigates to Stats, then commits the write and returns a managed 500. The draft and notice survive the trip back to Settings, and one explicit Refresh reads the committed result. The ledger checks the request paths and exact Bearer, `If-Match` and stream headers, plus unique `Idempotency-Key` values.
  - At 390px, the board stays in one column and Tasks controls with targets of at least 40×40px scroll into view inside their wrapper as focus moves. The page stays within the viewport.
- **F4/F5** runs the built app at 390px against the same managed loopback fixture.
  - The fixture seeds a missing input prompt with `emit: false` and marks three detail responses for the fetch shim to present as HTTP 503. Tasks and Attention retain their rows and Live status with a redacted, single-line cause. Retry stays disabled while the fourth detail GET is held. Releasing it restores the prompt in the same document, with one list GET and one retry in the request ledger.
  - The fixture holds the capacity PUT from 3 to 7 until the app reaches Stats, then commits 7 and returns a managed HTTP 500. Settings retains the draft and redacted notice, disables Save, and offers Check. Each check issues one node-info GET. A draining result reports effective capacity 0 and keeps Save disabled. The next check observes 7 after undraining. The ledger records one PUT with its idempotency key.

Each scenario serves the built files and writes a report and screenshot to a private temporary directory outside Git. The 1m timeout applies to each scenario. All four reports should have empty console, page and network diagnostic lists.
