#!/bin/sh
# Builds the .deb inside the Debian 13 container (called by scripts/build-deb.sh): packaging/deb/build.sh <version> <arch> <out.deb>
# Run from the repository root. Plain dpkg-deb, no debhelper.
set -eu
v=$1 arch=$2 out=$3
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
chmod 0755 "$root"
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w -X main.Version=$v" -o "$root/usr/bin/segno" ./cmd/segno
install -d "$root/DEBIAN" "$root/etc/segno" "$root/usr/share/doc/segno" \
	"$root/usr/lib/systemd/system"
install -m 0644 docs/artwork-providers.md "$root/usr/share/doc/segno/providers.md"
install -m 0644 docs/install.md "$root/usr/share/doc/segno/install.md"
install -m 0640 packaging/deb/segno.toml "$root/etc/segno/segno.toml"
install -m 0644 packaging/deb/segno.service "$root/usr/lib/systemd/system/segno.service"
install -m 0644 packaging/deb/conffiles "$root/DEBIAN/conffiles"
for s in preinst postinst prerm postrm; do
	install -m 0755 "packaging/deb/$s" "$root/DEBIAN/$s"
done
size=$(du -sk --exclude=DEBIAN "$root" | cut -f1)
sed -e "s/@VERSION@/$v/" -e "s/@ARCH@/$arch/" -e "s/@SIZE@/$size/" packaging/deb/control > "$root/DEBIAN/control"
dpkg-deb --root-owner-group -Zxz --build "$root" "$out" >&2
