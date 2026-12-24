#!/bin/sh
# Builds dist/segno_<version>_<arch>.deb in the Debian 13 CI container (scripts/Dockerfile.ci). Uses local Docker if
# present, else Docker on another host over ssh. Usage: scripts/build-deb.sh [ssh-host] [arch]
# (default: the host in `git config segno.buildHost`, amd64; arch is Debian's and Go's name, amd64 or arm64)
# The committed tree plus uncommitted changes to tracked files is built. Version from `git describe`:
# v0.11.0 → 0.11.0, 3 commits later → 0.11.0+3.gabc1234, uncommitted changes → +dirty.
# With Docker here the host is ignored; to name what follows it, pass any word, such as local.
set -eu
cd "$(dirname "$0")/.."
host=${1:-$(git config segno.buildHost || true)} arch=${2:-amd64}
if ! command -v docker >/dev/null 2>&1 && [ -z "$host" ]; then
	echo "build-deb: no Docker here; name an ssh host that has it, or set one: git config segno.buildHost <host>" >&2
	exit 1
fi
d=$(git describe --tags --always --dirty --match 'v[0-9]*')
dirty=
case $d in *-dirty) dirty=1 d=${d%-dirty} ;; esac
case $d in
v*) ;;
*) # dpkg would order untagged builds by their hash
	echo "build-deb: no v* tag below HEAD; tag a release first (git tag -a v0.11.0 -m ...)" >&2
	exit 1
	;;
esac
d=${d#v}
case $d in
*-*-g*) base=${d%-*-g*} rest=${d##*-g} n=${d#"$base"-} n=${n%%-g*} v="$base+$n.g$rest" ;;
*) v=$d ;;
esac
if [ -n "$dirty" ]; then case $v in *+*) v="$v.dirty" ;; *) v="$v+dirty" ;; esac; fi
deb="segno_${v}_${arch}.deb"
mkdir -p dist
tar=$(mktemp)
trap 'rm -f "$tar"' EXIT
git ls-files -z | xargs -0 sh -c 'for f; do [ -e "$f" ] && printf "%s\0" "$f"; done' _ |
	COPYFILE_DISABLE=1 tar --no-xattrs --null -T - -cf "$tar"
run="set -e
d=\$(mktemp -d); trap 'rm -rf \$d' EXIT
chmod 755 \"\$d\" # the user in the container may have another id
tar -xf - -C \"\$d\"
docker build -q -t segno-ci -f \"\$d/scripts/Dockerfile.ci\" \"\$d/scripts\" >/dev/null
docker run --rm -v \"\$d:/src:ro\" -v segno-ci-cache:/home/ci/.cache -e GOMODCACHE=/home/ci/.cache/gomod -e GOFLAGS=-buildvcs=false \
  segno-ci sh -c 'cp -r /src /tmp/w && cd /tmp/w && sh packaging/deb/build.sh $v $arch /tmp/out.deb && cat /tmp/out.deb'"
if command -v docker >/dev/null 2>&1; then
	sh -c "$run" < "$tar" > "dist/$deb.part"
else
	ssh "$host" "$run" < "$tar" > "dist/$deb.part"
fi
mv "dist/$deb.part" "dist/$deb"
echo "dist/$deb"
