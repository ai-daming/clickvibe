# #1198 / TestLiveAuthorizedUsrLocalToolPath — diagnosis (fsbox-check)

## Baseline (original command, log, exit)
- `cd apps && go test ./internal/fsbox/ -run TestLiveAuthorizedUsrLocalToolPath -v` → exit 1
- Log: tests/1198/baseline-run.log
  missing "ok-usrlocal-only-bin": `FAIL-usrlocal-listing:bin lib`, `FAIL-usrlocal-bin-siblings`, `FAIL-usrlocal-siblings`
- tool-read:authorized passed — the authorized alias itself works.

## Verdict: baseline product builds a wrong mount set for nested (masked-ambient) environments. Test entry is correct.

## Root cause chain
1. This worker's ambient mount namespace is itself an fsbox-style sandbox:
   `/usr` bound ro, `/usr/local` an empty tmpfs mask with authorized tool
   aliases bound inside it (`/usr/local/bin/mihomo`,
   `/usr/local/lib/node_modules/{@musistudio/claude-code-router,reasonix}`).
   See ambient-mountinfo.txt (each alias appears twice — peer-group duplicate mounts).
2. fsbox `layout()` (apps/internal/fsbox/fsbox.go) reads the ambient mount
   table (`mountPoints()`, /proc/self/mountinfo) and `mountMasks()`
   (apps/internal/fsbox/mounts.go) masks every mount point under a bound
   host path. `hiddenSet` contains the internal mask `/usr/local`, but
   mountMasks only skips the *exact* path, not mount points **already
   covered by** an existing mask. So mounts strictly inside the masked
   `/usr/local` are re-masked individually.
3. bubblewrap creates the mountpoint directories for those masks *inside*
   the empty `/usr/local` mask → phantom dirs `/usr/local/lib`,
   `/usr/local/lib/node_modules/...`, `/usr/local/bin/mihomo` appear in the
   box. The argv (argv-dump.log) shows:
   `--tmpfs /usr/local` then later `--tmpfs /usr/local/lib/node_modules/@musistudio/claude-code-router`,
   `--tmpfs /usr/local/lib/node_modules/reasonix`, `--tmpfs /usr/local/bin/mihomo` (each twice).
4. Verified empirically by running the product-generated argv verbatim:
   `/usr/local` = bin lib; `/usr/local/bin` = fsbox-live-tool mihomo;
   `cat /usr/local/lib/node_modules/reasonix/package.json` → ENOENT.

## Leak assessment
- No host content enters the box: the phantom entries are empty tmpfs
  mounts; every unauthorized host file read fails (cat → No such file).
- The violation is boundary *shape*: the masked /usr/local is not empty
  (`only bin` fails) and /usr/local/bin has a sibling. The test's original
  assertions remain valid and were not relaxed.

## Why this is product, not test
- The test uses the standard managed-launch entry (`runIn`, SystemRuntime,
  one alias under /usr/local) — the same shape production nested launches
  use. Any fsbox nested launch inside a worker whose /usr/local carries
  authorized tool aliases (exactly the #1198 dev-tool PATH environment)
  produces these phantom dirs. A plain host without ambient submounts
  under /usr/local passes, which is why this only surfaced live here.

## Suggested product fix direction (Lead scope; not implemented here)
- In `mountMasks`, skip a mount point whose path lies inside any path
  already in hiddenSet (spec.Hide / hideInternal) — the covering mask
  already hides it; re-masking it only makes bwrap create phantom parents.
- Secondary: dedup peer-group duplicate mountinfo entries (each alias
  currently yields the mask twice), and dedup masks/rebinds in general.
