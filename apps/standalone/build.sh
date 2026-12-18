#!/bin/sh
set -eu
cd "$(dirname "$0")"
dest=${1:-./dist}
mkdir -p "$dest"
# The legacy application also ships a clickvibe-daemon.
if [ -e "$dest/clickvibe-daemon" ] && ! go version -m "$dest/clickvibe-daemon" | grep -Fq 'github.com/ai-daming/clickvibe/apps/standalone/cmd/clickvibe-daemon'; then
  echo "Choose a separate standalone output directory. Existing clickvibe-daemon belongs to another build." >&2
  exit 1
fi
# Do not overwrite a running image in place. The polling process can be
# restarted separately while existing teams keep their descriptors.
for name in clickvibe-daemon clickvibe-server; do
  go build -trimpath -ldflags="-s -w" -o "$dest/$name.new" "./cmd/$name"
done
for name in clickvibe-daemon clickvibe-server; do
  mv -f "$dest/$name.new" "$dest/$name"
done
