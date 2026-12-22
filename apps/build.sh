#!/bin/sh
set -eu
cd "$(dirname "$0")"
dest=${1:-./dist}
mkdir -p "$dest"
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
for name in clickvibe-runner clickvibe-server clickvibe-intake clickvibe-backup; do
  go build -trimpath -ldflags="-s -w -X github.com/ai-daming/clickvibe/apps/internal/buildinfo.Version=$version" -o "$dest/$name.new" "./cmd/$name"
done
for name in clickvibe-runner clickvibe-server clickvibe-intake clickvibe-backup; do
  mv -f "$dest/$name.new" "$dest/$name"
done
