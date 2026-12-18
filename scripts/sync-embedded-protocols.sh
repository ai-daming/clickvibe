#!/bin/sh
set -eu

cd "$(dirname "$0")/.."

cp docs/issue-contract.md apps/internal/intake/issue-contract.md
