#!/bin/sh
set -eu
cd "$(dirname "$0")"
dest=${1:-./dist}
mkdir -p "$dest"
# Do not overwrite a running image in place. The polling process can be
# restarted separately while existing teams keep their descriptors.
# clickvibe-intake is optional: it only serves pre-issue discussions.
for name in clickvibe-runner clickvibe-server clickvibe-intake; do
  go build -trimpath -ldflags="-s -w" -o "$dest/$name.new" "./cmd/$name"
done
for name in clickvibe-runner clickvibe-server clickvibe-intake; do
  mv -f "$dest/$name.new" "$dest/$name"
done
