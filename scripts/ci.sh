#!/bin/sh
# CI checks: format, vet, tests with the race detector. Runs on macOS or Linux and inside the debian:13 container.
# Usage: scripts/ci.sh [quick]   (quick: without the race detector, a few minutes instead of half an hour)
set -eu
cd "$(dirname "$0")/.."
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
	echo "gofmt needed:"; echo "$unformatted"; exit 1
fi
go vet ./...
race=-race
[ "${1:-}" = quick ] && race=
go test $race -count=1 -timeout 45m ./... # with -race the playback tests take about 20 min in the container
