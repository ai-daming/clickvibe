#!/bin/sh
set -eu

cd "$(dirname "$0")/.."

cp docs/issue-contract.md apps/internal/intake/issue-contract.md
cp skills/manage-issues/references/drafting.md skills/manage-issues/references/fallback-template.md apps/internal/intake/
