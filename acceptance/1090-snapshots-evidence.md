# #1090 项目快照验收证据（Go/前端隔离、自定义身份、全局片段三重边界）

Candidate: working tree on baseline `0c4cd60a440001d8a3a4b7322e05676db30465dd`,
Linux/amd64. No product behavior change; only a new independent server
acceptance test file added:

- `apps/internal/server/acceptance_1090_snapshots_test.go`

Design anchors:

- `docs/design/team-identities-and-capabilities.zh-CN.md` §2.3（全局默认/项目追加/克隆覆盖）、§3（运行期冻结快照）、§5（冻结快照兼容字段）、§7.2/§7.3（多技术栈隔离、全局追加 vs 项目覆盖 + 运行期冻结）。

## Tested scenarios and acceptance mapping

`TestAcceptance1090SnapshotsProjectIsolationAndCustomSpecialists`:

1. Two projects (`clickvibe` Go and `mamamate` frontend) are served by one real
   Server instance. The two mounted snippets (edited through the real
   `/api/snippets` admin HTTP API) and the two project worker overlays
   (`/api/projects/{project}/identities/worker/overlay`) are different.
2. Ordinary Runner HTTP claims (`node.Client.Claim`) freeze each project's
   effective snapshot. The Go snapshot carries Go content and omits frontend
   content; the frontend snapshot carries frontend content and omits Go
   content and the Go project-local identities.
3. The Go project adds `design-reviewer` (reviewer) and `integrator` (worker)
   through the real project identity HTTP API. Both reach the frozen snapshot
   and appear in the Lead prompt under `# Specialists` with their declared
   scopes. A real `node.Execute`/`team.Dispatch` round staffs both custom
   identities: the integrator worker prompt renders its frozen guidance and
   Go snippet, the design-reviewer prompt renders its frozen reviewer
   guidance, and neither leaks frontend content.
4. A real frontend Team round consumes the frontend snapshot and renders only
   frontend content; its Lead and worker prompts contain no Go snippet,
   Go append or Go project-local identities.

`TestAcceptance1090SnapshotsGlobalSnippetBoundaries`:

1. Both projects inherit the global worker identity, which mounts a global
   snippet (`global-shared`). `appendproj` uses the default append overlay
   (project prompt append + project snippet), while `overrideproj` uses a
   clone-independent worker override (own prompt + own snippet).
2. Pre-update claims freeze `global-shared` V1 for `appendproj` and the
   independent override snapshot for `overrideproj`.
3. A real Team run for the `appendproj` in-flight job starts and holds its
   first Lead turn while the test updates the global snippet body to V2
   through the real admin HTTP API.
4. Post-update claims: the new `appendproj` task sees V2 in its frozen
   snapshot and prompt (fresh content digest and fresh 16-hex guidance
   version); the new `overrideproj` snapshot is byte-identical to its
   pre-update snapshot (same digest and same JSON content), with no global
   snippet or append content.
5. The in-flight Team is released after the update. Its worker prompt still
   carries V1 and the original project append/snippet, never V2. Archived
   Server events contain the original frozen snapshot digest
   (`identity snapshot <oldVersion>` note and the worker profile
   `Member.Version`), proving the Team consumed the old frozen hash. Fresh
   real Team runs for the new append and override claims then consume V2 and
   the unchanged override content respectively.

## Commands actually run and results

| Command (cwd `apps/`) | Exit | Result |
|---|---|---|
| `go test ./internal/server -run 'TestAcceptance1090Snapshots' -count=1 -timeout=240s` | 0 | ok, 9.770s (both new acceptance tests) |
| `go test -race ./internal/server -run 'TestAcceptance1090Snapshots\|TestIdentityFrozenClaimDriftRealServerClaim\|TestFreezeSnapshot' -count=1 -timeout=240s` | 0 | ok, 28.050s |
| `go test -race ./internal/team -run 'TestFrozenSnapshot' -count=1 -timeout=240s` | 0 | ok, 4.476s |
| `go test ./internal/protocol -run 'IdentitySnapshot\|Snapshot' -count=1 -timeout=120s` | 0 | ok, 0.019s |
| `go vet ./internal/server` | 0 | clean |
| `git diff --check HEAD^ HEAD` | 0 | clean (run after committing this candidate) |

## Real implementation vs controlled test doubles

- Real: `Server.New` + production HTTP handler (admin identity/snippet APIs and
  Runner execution endpoints) over a live `httptest` listener, real
  `node.Client` claim over HTTP, real `node.Execute`/`team.Dispatch`, real
  identity catalog/snippet persistence, real `freezeIdentitySnapshot` and
  `IdentitySnapshot.Validate`/`SnapshotDigest`, real Team prompt assembly and
  frozen identity binding.
- Controlled test doubles: in-memory Git host fixture (`boardRepo`/`fixture`)
  for issue/PR/merge records; scripted fake CLI models written by
  `writeProgressTeamModel` (they call the real MCP/HTTP endpoints and capture
  the exact prompts they receive); local `testRepo` Git repositories seeded by
  the existing test helper.

## Remaining gaps / scope boundaries

- Only Linux/amd64 was executed; macOS/Windows were not run for this candidate.
- Real AI CLI processes (Claude/Codex/Pi) were not launched; scripted fake CLI
  models performed the model turns while the product Team/Server paths ran.
- Cross-version compatibility acceptance (§5 legacy `WorkerProfiles` migration,
  new Runner + old Server local fallback, old Runner + new Server `unknown`)
  and runtime capability alert acceptance are owned by the compatibility and
  capability workers, not this snapshot file.
