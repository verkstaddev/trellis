#!/bin/sh
# Static checks: gofmt, go vet and an optional staticcheck pass.
set -eu

cd "$(dirname "$0")/.."

echo "== gofmt"
unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
	echo "These files need gofmt:"
	echo "$unformatted"
	exit 1
fi

echo "== go vet"
go vet ./...

echo "== go build"
go build ./...

if command -v staticcheck >/dev/null 2>&1; then
	echo "== staticcheck"
	staticcheck ./...
else
	echo "== staticcheck skipped (not installed: go install honnef.co/go/tools/cmd/staticcheck@latest)"
fi

echo "static checks passed"
