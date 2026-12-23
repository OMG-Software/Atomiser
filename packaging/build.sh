#!/bin/bash
# Builds the packages into dist/packages, or $OUT: atomiser-{ubuntu,debian}-amd64.deb and
# atomiser-{fedora,rhel}-x86_64.rpm. The names stay the same, so that links to the
# rolling release do; the version is inside.
set -euo pipefail
cd "$(dirname "$0")/.."

NFPM=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2

# 0~ sorts before every real version number, and the time makes each build newer
# than the one before it.
VERSION="${VERSION:-0~$(TZ=UTC git log -1 --abbrev=8 --date=format-local:%Y%m%d%H%M%S --format=%cd.g%h)}"
SOURCE_DATE_EPOCH="$(git log -1 --format=%ct)"
BUILD="$(mktemp -d)"
trap 'rm -rf "$BUILD"' EXIT
export VERSION SOURCE_DATE_EPOCH BUILD

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$BUILD/atomiser" ./cmd/atomiser

# The packaged settings are .env.example with the values of a production server.
cp .env.example "$BUILD/atomiser.env"
setting() {
	grep -q "^$1=" "$BUILD/atomiser.env" || { echo "$1 is missing from .env.example" >&2; exit 1; }
	sed -i "s|^$1=.*|$1=$2|" "$BUILD/atomiser.env"
}
setting ENV production
setting DATABASE_PATH /opt/atomiser/data/atomiser.db
setting UPLOAD_DIR /opt/atomiser/uploads
setting LISTEN_SOCKET /run/atomiser/atomiser.sock
setting WEBAUTHN_RP_ID example.com
sed -i '1,/^$/d' "$BUILD/atomiser.env" # how to use the example file
sed -i '1i # Settings of the Atomiser service. Apply changes with: systemctl restart atomiser\n' "$BUILD/atomiser.env"

out="${OUT:-dist/packages}"
rm -rf "$out"
mkdir -p "$out"
# nfpm may need a newer Go than Atomiser does. "auto" lets go download it, which
# setup-go turns off in CI.
package() { GOTOOLCHAIN=auto RELEASE="$2" go run "$NFPM" package -f packaging/nfpm.yaml -p "$1" -t "$out/$3"; }
package deb 1~ubuntu atomiser-ubuntu-amd64.deb
package deb 1~debian atomiser-debian-amd64.deb
package rpm 1.fedora atomiser-fedora-x86_64.rpm
package rpm 1.el atomiser-rhel-x86_64.rpm
(cd "$out" && sha256sum -- *.deb *.rpm > SHA256SUMS && cat SHA256SUMS)
