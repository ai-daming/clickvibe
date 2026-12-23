#!/bin/sh
set -eu
cd "$(dirname "$0")"
dest=${1:-./dist}
mkdir -p "$dest"
# Windows pilot build (GOOS=windows): produce only the native Runner
# binary as clickvibe-runner.exe. No frontend build is needed because the
# Runner does not embed the Web Console. Other target systems keep the
# original four artifacts and frontend behavior unchanged.
if [ "${GOOS-}" = windows ]; then
  names=clickvibe-runner
  suffix=.exe
else
  names="clickvibe-runner clickvibe-server clickvibe-intake clickvibe-backup"
  suffix=
fi
# Build the Web Console frontend first: the server embeds web/embed/dist
# via //go:embed, so the binaries below always ship the freshly built
# React app. A pure `go test` without this step still compiles because the
# embed package keeps a tracked minimal fallback page.
# Set CV_SKIP_WEB_BUILD=1 only when the frontend was already built in the
# same run (CI pre-builds it before the parallel Go checks start): Vite
# empties embed/dist while rebuilding, which would race a concurrent Go
# compile of the embed package.
if [ "${GOOS-}" != windows ] && [ "${CV_SKIP_WEB_BUILD-}" != 1 ]; then
  (
    cd web
    npm ci --no-fund --no-audit
    npm run build
  )
fi
# One authoritative version per build, shared by all binaries and shown in
# the Web Console footer (see internal/buildinfo).
version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
# The raw identifier passes safely through both parsers it meets. The shell:
# "$version" expands after quoting is resolved, so special characters in the
# value can neither split the word nor trigger expansion. The go command's
# -ldflags splitting (cmd/internal/quoted.Split) takes inner quotes
# literally and refnames contain no spaces or control characters, so the
# value stays one token. Any escaping here would reach the linker literally
# and corrupt the version.
# Do not overwrite a running image in place. The polling process can be
# restarted separately while existing teams keep their descriptors.
# clickvibe-intake is optional: it only serves pre-issue discussions.
# clickvibe-backup is the operator's offline backup/restore tool.
for name in $names; do
  go build -trimpath -ldflags="-s -w -X github.com/ai-daming/clickvibe/apps/internal/buildinfo.Version=$version" -o "$dest/$name$suffix.new" "./cmd/$name"
done
for name in $names; do
  mv -f "$dest/$name$suffix.new" "$dest/$name$suffix"
done
