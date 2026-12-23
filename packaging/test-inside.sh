#!/bin/bash
# The part of test.sh that runs inside the container.
set -euo pipefail
fail() { echo "FAILED: $*" >&2; journalctl -u atomiser -n 30 --no-pager >&2 || true; exit 1; }
step() { echo "== $*"; }
is() { [[ "$2" = "$3" ]] || fail "$1: got '$2', want '$3'"; }

for _ in $(seq 60); do
	case "$(systemctl is-system-running 2>/dev/null || true)" in running | degraded) break ;; esac
	sleep 0.5
done
if command -v apt-get >/dev/null; then
	export DEBIAN_FRONTEND=noninteractive
	install() { apt-get install -yq --no-install-recommends "$1" >/tmp/log 2>&1 || { cat /tmp/log; fail "installing $1"; }; }
	remove() { apt-get remove -yq atomiser >/dev/null; }
else
	install() { dnf -y install "$1" >/tmp/log 2>&1 || { cat /tmp/log; fail "installing $1"; }; }
	remove() { dnf -y remove --noautoremove atomiser >/dev/null; }
fi
# dnf also accepts an upgrade as an "install" of a newer file.
answers() {
	for _ in $(seq 40); do
		curl -sf --unix-socket /run/atomiser/atomiser.sock http://localhost/healthz >/dev/null && return
		sleep 0.25
	done
	fail "the site does not answer"
}
pid() { systemctl show -p MainPID --value atomiser; }
bootstrap() { # as docs/DEPLOYMENT.md says
	systemd-run --pipe --wait --collect --quiet -p User=atomiser -p WorkingDirectory=/opt/atomiser \
		-p EnvironmentFile=/etc/atomiser/atomiser.env \
		/opt/atomiser/bin/atomiser bootstrap --email admin@example.com --name Admin 2>&1
}

if command -v selinuxenabled >/dev/null && selinuxenabled; then
	fail "SELinux of the host is within reach, and installing the package would change it"
fi
# Whether nginx could use the socket. The policy is only looked at, not enforced.
socket_type() { matchpathcon -n /run/atomiser/atomiser.sock | cut -d: -f3; }

step "install"
install /old/*
grep -q "Atomiser is installed" /tmp/log || fail "no next steps shown"
answers
is "service" "$(systemctl is-active atomiser) $(systemctl is-enabled atomiser)" "active enabled"
is "worker unit" "$(systemctl is-enabled atomiser-worker || true)" "disabled"
is "service user and group" "$(stat -c %U:%G "/proc/$(pid)")" "atomiser:atomiser"
is "home and shell" "$(getent passwd atomiser | cut -d: -f6,7)" "/opt/atomiser:/usr/sbin/nologin"
is "primary group" "$(id -gn atomiser)" "atomiser"
[[ "$(id -u atomiser)" -lt 1000 ]] || fail "not a system user"
is "permissions" "$(stat -c '%n %U:%G %a' /etc/atomiser/atomiser.env /opt/atomiser/{bin/atomiser,data,uploads})" \
"/etc/atomiser/atomiser.env root:root 600
/opt/atomiser/bin/atomiser root:root 755
/opt/atomiser/data atomiser:atomiser 700
/opt/atomiser/uploads atomiser:atomiser 755"
if [[ -d /etc/selinux/targeted ]]; then is "label of the socket" "$(socket_type)" httpd_var_run_t; fi
# Logged after encoding a clip inside the service's sandbox.
for _ in $(seq 40); do grep -q "ready to transcode" <<<"$(journalctl -u atomiser)" && break; sleep 0.25; done
journalctl -u atomiser | grep "ready to transcode" || fail "ffmpeg cannot encode"
grep -q "One-time password" <<<"$(bootstrap)" || fail "bootstrap"

step "upgrade"
echo "# mine" >>/etc/atomiser/atomiser.env
echo video >/opt/atomiser/uploads/keep
before="$(pid)" binary="$(sha256sum </opt/atomiser/bin/atomiser)"
version() { dpkg-query -W -f '${Version}' atomiser 2>/dev/null || rpm -q atomiser; }
was="$(version)"
install /new/*
answers
if [[ -d /etc/selinux/targeted ]]; then is "label of the socket" "$(socket_type)" httpd_var_run_t; fi
[[ "$(version)" != "$was" ]] || fail "still at $was"
[[ "$(pid)" != "$before" ]] || fail "the old version is still running"
echo "$was -> $(version), binary changed: $([[ "$binary" = "$(sha256sum </opt/atomiser/bin/atomiser)" ]] && echo no || echo yes)"
[[ "$(tail -n 1 /etc/atomiser/atomiser.env)" = "# mine" ]] || fail "the settings were replaced"
grep -q "already exists" <<<"$(bootstrap)" || fail "the database was replaced"

step "upgrade of a disabled service"
systemctl disable --now atomiser 2>/dev/null
if command -v apt-get >/dev/null; then apt-get install -yq --reinstall /new/* >/dev/null 2>&1; else dnf -y reinstall /new/* >/dev/null 2>&1; fi
is "service" "$(systemctl is-active atomiser || true) $(systemctl is-enabled atomiser || true)" "inactive disabled"
systemctl enable --now atomiser 2>/dev/null
answers

step "remove"
remove
is "service" "$(systemctl is-active atomiser || true)" "inactive"
if [[ -d /etc/selinux/targeted ]]; then is "label of the socket" "$(socket_type)" var_run_t; fi
[[ ! -e /opt/atomiser/bin ]] || fail "the program is still there"
[[ -s /opt/atomiser/data/atomiser.db ]] && [[ -e /opt/atomiser/uploads/keep ]] || fail "data was deleted"
getent passwd atomiser >/dev/null || fail "the owner of the data was deleted"

step "install again"
install /new/*
answers
is "service" "$(systemctl is-active atomiser) $(systemctl is-enabled atomiser)" "active enabled"
grep -q "already exists" <<<"$(bootstrap)" || fail "the old database is not used"

if command -v apt-get >/dev/null; then
	step "purge"
	apt-get purge -yq atomiser >/dev/null 2>&1
	[[ ! -e /etc/atomiser/atomiser.env ]] || fail "the settings are still there"
	[[ -s /opt/atomiser/data/atomiser.db ]] || fail "data was deleted"
fi
echo "== all passed"
