#!/bin/bash
# Installs, upgrades and removes a package in a container that runs systemd.
#   packaging/test.sh IMAGE OLD-PACKAGE NEW-PACKAGE
# Needs podman. The container is privileged, because the service sets up a sandbox
# of its own.
set -euo pipefail
image="$1" old="$(realpath "$2")" new="$(realpath "$3")"
here="$(cd "$(dirname "$0")" && pwd)"

# What an administrator has before installing: the distribution with systemd and,
# on RHEL, the repositories that docs/DEPLOYMENT.md asks for. policy-rc.d keeps
# packages from starting services in Debian's container images.
base="atomiser-test-$(tr -c 'a-z0-9\n' - <<<"${image##*/}")"
podman build -q -t "$base" -f - "$here" <<DOCKERFILE
FROM $image
RUN if command -v apt-get >/dev/null; then \
      apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends systemd dbus curl procps \
        && rm -f /usr/sbin/policy-rc.d; \
    else \
      dnf -y install systemd procps-ng selinux-policy-targeted policycoreutils libselinux-utils && . /etc/os-release && case "\$PLATFORM_ID" in \
      platform:el*) dnf -y install epel-release && /usr/bin/crb enable;; esac && case "\$PLATFORM_ID" in \
      platform:el10) dnf -y install https://mirrors.rpmfusion.org/free/el/rpmfusion-free-release-10.noarch.rpm && dnf -y install ffmpeg;; esac; \
    fi
CMD ["/usr/lib/systemd/systemd"]
DOCKERFILE

box="$(podman run -d --rm --privileged --systemd=always "$base")"
trap 'podman rm -ft 0 "$box" >/dev/null' EXIT
podman exec "$box" mkdir /old /new
podman cp "$old" "$box:/old/" && podman cp "$new" "$box:/new/" && podman cp "$here/test-inside.sh" "$box:/test.sh"
podman exec "$box" bash /test.sh
