#!/bin/sh
# Run scripts/ci.sh in the Debian 13 container. Uses local Docker if present, else Docker on another host over
# ssh. Usage: scripts/ci-container.sh [ssh-host] [quick]
# (default: the host in `git config segno.buildHost`, with the race detector; quick: scripts/ci.sh quick)
# The committed tree (git HEAD) is tested, plus uncommitted changes to tracked files.
# With Docker here the host is ignored; to name what follows it, pass any word, such as local.
set -eu
cd "$(dirname "$0")/.."
host=${1:-$(git config segno.buildHost || true)} mode=${2:-full}
if ! command -v docker >/dev/null 2>&1 && [ -z "$host" ]; then
	echo "ci-container: no Docker here; name an ssh host that has it, or set one: git config segno.buildHost <host>" >&2
	exit 1
fi
tar=$(mktemp)
trap 'rm -f "$tar"' EXIT
# Tracked files that still exist in the working tree.
git ls-files -z | xargs -0 sh -c 'for f; do [ -e "$f" ] && printf "%s\0" "$f"; done' _ |
	COPYFILE_DISABLE=1 tar --no-xattrs --null -T - -cf "$tar"
run="mode=$mode"'; set -e
d=$(mktemp -d); trap "rm -rf $d" EXIT
chmod 755 "$d" # the user in the container may have another id
tar -xf - -C "$d"
docker build -q -t segno-ci -f "$d/scripts/Dockerfile.ci" "$d/scripts" >/dev/null
docker run --rm -v "$d:/src:ro" -v segno-ci-cache:/home/ci/.cache -e GOMODCACHE=/home/ci/.cache/gomod -e GOFLAGS=-buildvcs=false \
  segno-ci sh -c "cp -r /src /tmp/w && cd /tmp/w && sh scripts/ci.sh $mode"'
if command -v docker >/dev/null 2>&1; then
	sh -c "$run" < "$tar"
else
	ssh "$host" "$run" < "$tar"
fi
