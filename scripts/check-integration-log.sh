#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -ne 1 ] || [ ! -s "$1" ]; then
  echo "ERROR: Expected a nonempty Go integration test log." >&2
  exit 1
fi

# Go indents nested subtest results. Reject skips/failures at every depth.
results='^[[:space:]]*--- (SKIP|FAIL):|^FAIL([[:space:]]|$)|^panic:'
if grep -Eq "$results" "$1"; then
  grep -nE "$results" "$1" >&2
  echo "ERROR: Integration tests must pass with zero skipped tests." >&2
  exit 1
fi

if grep -Eiq 'set .*DATABASE_URL|DATABASE_URL.*not set' "$1"; then
  echo "ERROR: Integration database configuration is missing." >&2
  exit 1
fi
