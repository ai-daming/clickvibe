#!/bin/sh
set -eu

cd "$(dirname "$0")/.."

sync_daemon() {
    destination=apps/daemon/internal/review/embedded/clickvibe-pr-analyze
    rm -rf "$destination"
    mkdir -p "$destination"
    cp -R skills/clickvibe-pr-analyze/. "$destination/"
}

sync_bridge() {
    destination=apps/feishu-bridge/internal/protocol/embedded
    rm -rf "$destination/clickvibe-grill"
    mkdir -p "$destination/clickvibe-grill"
    cp -R skills/clickvibe-grill/. "$destination/clickvibe-grill/"
    cp docs/issue-contract.md "$destination/issue-contract.md"
}

case "${1:-all}" in
    all) sync_daemon; sync_bridge ;;
    daemon) sync_daemon ;;
    feishu-bridge) sync_bridge ;;
    *) printf 'Usage: %s [daemon|feishu-bridge|all]\n' "$0" >&2; exit 2 ;;
esac
