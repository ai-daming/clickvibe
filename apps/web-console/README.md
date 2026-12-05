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

The console verifies the control token with `GET /api/v1/node/info` before saving it in local storage. Reload verifies the stored token again. The console sends the token in the Bearer authorization header for node info and the fetch-based event stream. Signing out or receiving a stream 401 clears the credential and the Query cache. On SSE resync, the console refetches node info and resumes with the supplied cursor in `Last-Event-ID`.

Vite writes the generated site to `apps/daemon/internal/webui/dist/`. Build it before compiling the Daemon to embed the console. A fresh checkout embeds the tracked fallback page. Run `go test ./...` from `apps/daemon` in either state.

## Browser QA

Install Playwright 1.61.1 and its Chromium as directed in [Browser QA](../../docs/design/browser-qa.md). Set `BROWSER_QA_PLAYWRIGHT_DIR` and run from the repository root:

```sh
pnpm --dir apps/web-console build
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/shell.scenario.json --timeout 1m
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/failures.scenario.json --timeout 1m
```

- **Shell** checks real login against a loopback fixture, exact Bearer GET requests, the node snapshot and live status, layout at 360px, 390px and 1280px, keyboard focus and navigation on all four tabs, direct loads, fresh-document reload with token re-verification, and credential removal on logout. The harness supplies an in-page SSE body so deliberate cancellation does not add a browser network diagnostic.
- **Failures** injects fetch responses at the browser boundary and asserts login 401, 500, malformed and network diagnostics, credential redaction, terminal stream 401, exact int64 resync replay with a visibly refreshed snapshot, and reconnect delay with a resumed event ID.

Each scenario serves the built files and writes a report and screenshot to a private temporary directory outside Git. The expected console, page and network diagnostic lists are empty in both reports.
