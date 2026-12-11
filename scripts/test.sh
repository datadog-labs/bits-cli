#!/usr/bin/env bash
#
# test.sh - run the unit tests of every module in the repository.

set -euo pipefail
set -m

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SRC_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

cd "$SRC_DIR"

# tools/licenses is a nested module: the license detector and its dependency
# tree are kept out of the shipped module (see tools/licenses/main.go's
# package doc for why), so root-module test runs never reach it and it needs
# its own pass.
# These tests read the root module's dependency files, outside this module's
# test-cache inputs. Always rerun them when checking the current inventory.
# Run it alongside the root suite and buffer its output so failures stay readable.
licenses_out="$(mktemp)"
licenses_pid=""
root_pid=""
cleanup() {
    for pid in "$root_pid" "$licenses_pid"; do
        [[ -n "$pid" ]] || continue
        kill -- "-$pid" 2>/dev/null || kill "$pid" 2>/dev/null || true
    done
    wait 2>/dev/null || true
    rm -f -- "$licenses_out"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

go -C tools/licenses test -count=1 ./... </dev/null >"$licenses_out" 2>&1 &
licenses_pid=$!
go test ./... </dev/null &
root_pid=$!

status=0
wait "$root_pid" || status=1
root_pid=""
wait "$licenses_pid" || status=1
licenses_pid=""
cat "$licenses_out"
(( status == 0 )) || exit "$status"

printf 1>&2 "test: all good.\n"
