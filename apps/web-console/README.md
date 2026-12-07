# ClickVibe Web Console

Use the ClickVibe Web Console to monitor node health and live task updates, review the attention queue, manage node capacity and repository overrides, and view delivery and token statistics. Tasks, individual task details, Attention, Settings, Stats and Maintenance Playbooks support direct URLs. The console uses a desktop sidebar and a fixed four-tab bar below 640px. On a focused task row, `j` and `k` move between rows and Enter opens the focused task. On desktop, Cmd+K or Ctrl+K opens the task search palette. Choose System, Light or Dark from the theme selector. The console saves the preference when local storage is available.

To open the console in a standalone window, use your browser's install or Add to Home Screen command on the deployed HTTPS console. See the [deployment guide](../daemon/deploy/) for the HTTPS proxy templates.

## Maintenance Playbooks

Open Maintenance Playbooks from the desktop sidebar or the book icon in the mobile header. Select a managed
repository and a playbook, enter the target scope, and put each optional non-goal or constraint on its own line.
Preview Contract displays the daemon-rendered title and complete Markdown. Editing any field clears the preview.
Create Maintenance Issue submits the previewed request and shows the confirmed GitHub issue and a Tasks link.
Discovery is asynchronous. If the daemon reports a scan warning, follow its guidance before expecting the issue in Tasks.

The console keeps one creation record per origin and browser tab, including the exact request and key. It saves
the record before sending the POST. The record survives route changes and same-tab reloads when session storage is
available. It remains until you clear it through a permitted action or the browser discards the tab's session storage.
If session storage is unavailable, the guard lasts for the current document and survives in-app navigation.
Draft form fields and unsubmitted previews live only on the page.

After a lost response, Retry same creation sends the original bytes and key so the daemon can consult its durable
journal. A pending record can represent an attempt that is still running or one that stopped before recording its
result. For a persistent pending response, confirm the previous attempt has stopped and check its outcome on
GitHub before starting a new preview. An absent issue does not establish that the attempt stopped. Starting a
new preview clears the local record and requires a fresh contract preview before another creation. A recorded
GitHub failure stays failed when replayed. The console cannot verify the outcome check or recover a key lost
through tab closure, cleared or unavailable storage, or use of another browser. The daemon journal persists
independently of browser state.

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

On first run, create the initial administrator through the setup screen while access is restricted. On subsequent visits,
sign in with the daemon account. The console checks session status on boot. The browser attaches the same-origin HttpOnly
session cookie to protected API requests and the fetch-based event stream. Signing out revokes the current session and
clears cached cockpit data. If a protected request reports an expired session, sign in again.

Keep the optional `ClickVibe-Session-Ref` response header when proxying the daemon. Authenticated status and successful
setup and sign-in responses use it to identify the same cookie session through reload or renewal. Before sending a
password change, the console saves the reference as a pending marker in that tab's `sessionStorage`. If the outcome
is uncertain, reopen Change password to see the verification actions. Verify which password signs in using a private
window or separate browser profile, then confirm the result in the original session. The console uses an in-memory
guard when an older daemon omits the header or browser storage is unavailable.

During migration from a former console build, clear site data for the console origin to remove the legacy local storage
entry. This also signs out the browser and resets its theme preference. The current console uses local storage for the
theme preference. Rotate any machine credential previously saved by the former build and update its machine clients.

On SSE resync, the console resumes with the supplied cursor in `Last-Event-ID` and refreshes the node snapshot. It marks the cached snapshot as recovering in the desktop status bar, sidebar and Tasks page even when the stream is Live. Transient failures follow the usual 1s and 2s retry delays, then continue with capped backoff until a new snapshot arrives, a terminal failure occurs or the session ends. Repeated resyncs share the active recovery. A terminal snapshot failure leaves the snapshot marked stale with a redacted diagnostic, and a successful snapshot clears the warning.

Vite writes the generated site to `apps/daemon/internal/webui/dist/`. Build it before compiling the Daemon to embed the console. A fresh checkout embeds the tracked fallback page. Run `go test ./...` from `apps/daemon` in either state.

## Browser QA

Install Playwright 1.61.1 and its Chromium, then export `BROWSER_QA_PLAYWRIGHT_DIR` with the installed package path. Set `CLICKVIBE_BROWSER_QA` to the Daemon binary. The Daemon provides this variable to agents automatically. Run the build and scenarios from the repository root. [Browser QA setup](../../docs/design/browser-qa.md)

```sh
pnpm --dir apps/web-console install --frozen-lockfile
pnpm --dir apps/web-console build
"$CLICKVIBE_BROWSER_QA" browser-qa --help
for scenario in apps/web-console/qa/*.scenario.json; do
  "$CLICKVIBE_BROWSER_QA" browser-qa --scenario "$scenario" --timeout 1m || break
done
```

- **Auth** checks first-run setup and direct cockpit entry, logout and reload, invalid credentials and a manual retry after a rate limit, password change, and expired-session handling. It verifies HttpOnly cookie transport on actual API and SSE requests, including a live update and cursor resume. After an applied password change loses its acknowledgement, Auth reloads the same iframe, checks the recovered verification actions, and confirms the ledger contains exactly one password POST before isolated sign-in and operator confirmation. The fixture uses synthetic accounts and records only safe auth metadata.
- **Shell** checks authenticated GET requests for the node, tasks, stats, and repository configuration, plus stream state, layout at 360px, 390px and 1280px, keyboard focus and navigation, direct loads, cookie-backed reloads, and logout.
- **Failures** injects expected responses at the fetch boundary to verify safe auth diagnostics, stream expiry, reconnect timing and exact int64 cursor replay. The staged recovery case keeps a stale node visible through three redacted snapshot failures and verifies the next automatic read refreshes it in place while the stream remains Live.

- **M2** runs the built app at 1280px and 390px against a managed loopback fixture. It verifies live task and partial heartbeat updates, cockpit search and navigation, capacity and backend availability, both Stats windows, stage and task Drain/Undrain, Scan, and Hard Stop.
  - Attention recovery uses a list cursor that tracks fixture state. The test delivers an open frame at the exact list cursor before the desktop commit and after the mobile commit, with detail reads held while checking stream hydration. A retention resync sends the latest cursor and closes the connection. The next request resumes with that exact `Last-Event-ID` and receives no historical open frame. The lost prompt comes from a scoped, flattened task detail response. A later resolution survives stale replay of the open payload.
  - Repository overrides exercise normal saves, the 409 Refresh flow, and draft retention on redacted 400 and 500 errors. The fixture parks one PUT while the console navigates to Stats, then commits the write and returns a managed 500. The draft and notice survive the trip back to Settings, and one explicit Refresh reads the committed result. The ledger checks the request paths and authenticated cookie transport, `If-Match` and stream headers, plus unique `Idempotency-Key` values.
  - At 390px, the board stays in one column and Tasks controls with targets of at least 40×40px scroll into view inside their wrapper as focus moves. The page stays within the viewport.
- **F4/F5** runs the built app at 390px against the same managed loopback fixture.
  - The fixture seeds a missing input prompt with `emit: false` and marks three detail responses for the fetch shim to present as HTTP 503. Tasks and Attention retain their rows and Live status with a redacted, single-line cause. Retry stays disabled while the fourth detail GET is held. Releasing it restores the prompt in the same document, with one list GET and one retry in the request ledger.
  - The fixture holds the capacity PUT from 3 to 7 until the app reaches Stats, then commits 7 and returns a managed HTTP 500. Settings retains the draft and redacted notice, disables Save, and offers Check. Each check issues one node-info GET. A draining result reports effective capacity 0 and keeps Save disabled. The next check observes 7 after undraining. The ledger records one PUT with its idempotency key.
- **Full Console** runs the built console against a managed loopback fixture at 1280px and 390px. Each stage reports its own assertion result.
  - The sign-in gate opens a fixture session over HTTP. The populated cockpit goes Live and renders an attention prompt from a fixture SSE frame.
  - The harness checks focus, default prevention and editing for `j` and `k` in cockpit search and both control textareas. It verifies task-row focus movement, both palette chords, search results and Enter navigation.
  - Task detail renders the Actor tree, Mailbox and Trace rows from the fixture log endpoint. Reply resolves attention and enables Steer. The ledger records exactly one POST per action with the expected body, authenticated cookie and distinct idempotency key. Settings shows backend availability, node capacity and repository configuration.
  - At 390px the task detail fills the viewport and stays within its width. The scenario exercises System, Light and Dark, verifies theme persistence on reload, and checks the desktop and mobile theme controls. An isolated iframe denies storage before boot and verifies the System fallback and in-memory theme changes. The linked standalone manifest and icons are fetched from the built assets.

- **Task Detail** exercises direct task routes, actor and log views, cursor-backed log navigation, and live updates on the built console.
- **Task Detail Actions** checks task writes, wire bodies and idempotency keys, redacted failure notices, and recovery through the available actions.

- **Maintenance** runs the built console at 1280px and 390px. It verifies navigation, required inputs, the daemon-shaped
  catalog, the complete preview, and a simulated lost create response. It reloads the tab, recovers the original intent,
  and checks the receipt, scan warning and Tasks link. The local ledger asserts two preview POSTs and two create POSTs
  with identical creation keys and bodies for one synthetic publication. A second flow checks persistent pending
  recovery at both widths, including reload, exact replay and a confirmed local exit with zero maintenance POSTs.
  The app fetch boundary presents managed responses as HTTP 502 and HTTP 409.
  Run `"$CLICKVIBE_BROWSER_QA" browser-qa --scenario apps/web-console/qa/maintenance.scenario.json --timeout 1m`
  from the repository root.

Each scenario serves the built files and writes a report and screenshot to a private temporary directory outside Git. The 1m timeout applies to each scenario. Reports should have empty console, page and network diagnostic lists.
