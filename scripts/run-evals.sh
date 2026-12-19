#!/bin/sh
# Run the recorded eval scenarios with the built-in mock provider.
# Usage: scripts/run-evals.sh [--json] [--scenario <id>]
set -eu

cd "$(dirname "$0")/.."

BIN="${TRELLIS_BIN:-}"
if [ -z "$BIN" ]; then
	BIN="$(mktemp -d)/trellis"
	go build -o "$BIN" ./cmd/trellis
fi

exec "$BIN" eval "$@"
