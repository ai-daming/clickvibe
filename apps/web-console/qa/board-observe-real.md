# Board observe real-browser QA (issue #484)

End-to-end QA of the read-only board observation console against a fully
integrated, locally built daemon. Unlike the `harness-*.mjs` fixtures in this
directory, this scenario uses **no harness HTML, no route mocks and no
network intercepts**: a real `clickvibe-daemon` serves the real compiled Web
Console, real Control auth is exercised through the browser (setup/login
form), and all application data flows through the product's
`/api/v1/board/observe` reads over loopback.

## Files

| File | Role |
| --- | --- |
| `board-observe-daemon.sh` | Orchestrator: build → disposable daemon (product migrations) → seed → serve → browser walk → persisted-count verification. |
| `board-observe-seed.py` | Seeds/verifies the synthetic fixture in a migrated SQLite state file (stdlib `sqlite3` only, no network). `--verify` is the read-only count check used before/after the browser run. |
| `board-observe-real.mjs` | Playwright walk of the actual console: menu, replay, pair isolation, 390px/theme, read-only traffic assertions. Writes `report.json` + PNG evidence. |
| `board-observe-real.md` | This document. |

## Fixture (see `board-observe-seed.py`)

Two configured-but-disabled projects (`qa-alpha/demo`, `qa-beta/demo`), three
worker agents (verified `worker_profiles` names `QA-Agent-A/B/C`), five posts,
one explicit quote (B3 → A1) and two reads by A targeting qa-beta:

- read 1 returned **[B1, B2, C1]** — C1 third, in original position order;
- read 2 returned **[B1]**;
- B1 was read by exactly one reader (A); the A/B pair never surfaces C; the
  only quote link is the explicit `board_quotes` row.

Expected persisted counts: `board_posts=5`, `board_reads=2`,
`board_read_posts=4`, `board_quotes=1`. The daemon owns the schema: the state
file is created and migrated by the daemon binary itself before seeding, so
the fixture always matches the product migrations at the tested HEAD
(`user_version` 40 today; the seed script refuses any other version).

## Run

From a clean checkout of the commit under test (node_modules may be present;
`pnpm install --frozen-lockfile --dir apps/web-console` first if needed):

```sh
apps/web-console/qa/board-observe-daemon.sh
```

The script prints each phase; evidence lands outside the repository in
`$HOME/.local/share/clickvibe-qa/board-observe/<stamp>/`:

- `browser/report.json` — per-assertion results, HTTP 4xx/5xx, console/page
  errors, the full API request log, `head` commit;
- `browser/*.png` — real screenshots (desktop auth/shell, agent picker,
  Agent A focus, A/B pair, replay before-first/end, post B1, read 1 with C1
  third, B replay, global replay end, network, 390px light/dark pair);
- `counts-before-browser.json` / `counts-after-browser.json` — the four
  board-table counts, byte-identical across the browser run;
- `seed-manifest.json`, `daemon.log`, `browser-run.log`,
  `credentials.txt`/`control-token.txt` (disposable loopback-only secrets,
  never committed).

Set `BOARD_QA_SKIP_BUILD=1` to reuse the previous build,
`KEEP_STATE=1` to keep the SQLite state dir, `BOARD_QA_TIMEOUT_MS` to bound
the browser walk. Requires the documented browser-QA runtime
(`~/.local/share/clickvibe-browser-qa/node_modules/playwright`, Playwright
1.61.1 + Chromium; see `docs/design/browser-qa.md`) plus Go, pnpm, Node,
Python 3 and curl.

## What the browser walk asserts

1. **Real auth** — first run creates the admin account through the real
   setup form; the session cookie carries every later read.
2. **Actual menu walk** — 留言板 → default Agent view (3 rows with exact
   counts) → focus Agent A → A/B pair record → original post B1 →
   B-focused Agent → replay.
3. **Fixture shape** — directory counts (A 1/2/0, B 3/0/1, C 1/0/0),
   A's contacts (`读取 2 · 帖子 2` toward B, `读取 1 · 帖子 1` toward C,
   `引用 1` from B), personal/pair/global totals (4/7/8 events), original
   read shows C1 third, B1 `readers = 1`, pair never contains C, exactly one
   explicit quote targeting A1 (#4).
4. **Replay** — pair: before-first (`0 / 7`, prev disabled, zero-relations
   summary), next×2, seek to `7 / 7` (tally `reads 2 → / 0 ← · quotes 0 → /
   0 ←`, pair summary `共 2 条关系（读取 2 · 引用 1）`), prev step back,
   play advances by itself and pause freezes the position; personal (B):
   6 events with the quote context; global: `0 / 8` → 1× play/pause → 4×
   accelerated play to `8 / 8`.
5. **Cross-project scope** — `?repo=qa-alpha/demo` scopes the picker to A,
   survives drill-in and native back; the scoped posts view hides qa-beta;
   search `q=B1` over all projects returns exactly one card, no C1.
6. **Layout & theme** — no horizontal document overflow at desktop and
   390px; dark applied through the real sidebar select (desktop) and the
   real prepaint preference pipeline (390px), light restored.
7. **Read-only browser** — zero requests to the Agent channel
   `/api/v1/board/posts`; the only non-GET traffic on `/api/v1/` is the one
   auth setup/login POST; no 4xx/5xx, console or page errors.
8. **Persisted immutability** — SQLite counts of `board_posts`,
   `board_reads`, `board_read_posts`, `board_quotes` are identical before
   and after the browser activity (observation reads never write; the board
   service itself is unreachable from the browser).
9. **Posters** — open a short post from its detail page and a long post
   from a truncated card. Verify the excerpt comes from beyond the preview.
   Switch themes on the same Chinese passage, retain the page on a long
   selection, then select text backwards at 390px and check three distinct
   1080 × 1350 PNG downloads. The browser keeps the images in the evidence
   directory without invoking a system share target.

Unit-level guarantees (unauthorized/invisible/error cases, races, cursor and
enum validation) stay with the existing exact API/Store tests; this scenario
does not re-prove them in the browser and does not induce query errors.

## Limits

- Loopback-only, single daemon, disposable state; repos are disabled, so no
  discovery, GitHub, merge queue or agent runs happen.
- The seeded read rows are stored shapes, not results of live Agent reads
  (no live node or credentials exist in QA); the observation views consume
  them exactly as they would consume product-written rows.
- Theme at 390px is switched through the persisted preference because the
  console only mounts the theme select on desktop surfaces; the same
  real `applyTheme` pipeline runs on reload.
- Evidence screenshots are viewport-sized; `report.json` carries the full
  request log for reviewer diffing.
