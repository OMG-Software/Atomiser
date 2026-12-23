# Atomiser Deployment Guide — Fedora 44

This guide covers a production deployment of Atomiser on **Fedora 44** using **nginx** as the reverse proxy and **systemd** to run the service.

There are also packages for Ubuntu, Debian, Fedora and RHEL. They do sections 1, 2, 5 and 9 of this guide for you: see [Install a package](#install-a-package).

Atomiser is one static binary. Templates, static files and database migrations are compiled into it, so a server needs that file, a configuration file, two data directories and ffmpeg. There is no language runtime and nothing else to install.

> **Already running the Python version?** Go straight to [Upgrading from the Python version](#11-upgrading-from-the-python-version). Your database, uploads, accounts and passwords carry over.

The example domain used below is `example.com`. Replace it with your own domain wherever it appears.

---

## What you need

- A Fedora 44 server (Server or Cloud edition) with root or sudo access.
- `ffmpeg` and `ffprobe`, with the **`libopenh264`** or the **`libx264`** encoder.
- `nginx`.
- `certbot` and the nginx plugin.
- The `sqlite3` command-line tool, used by the backup, upgrade and
  troubleshooting steps below. Atomiser itself does not need it.
- A domain name pointed at your server.
- On your development machine: Go (the version in `go.mod` or newer) and `make`.

Install the base dependencies with `dnf`:

```bash
sudo dnf update -y
sudo dnf install -y ffmpeg-free openh264 nginx sqlite policycoreutils-python-utils
sudo dnf install -y certbot python3-certbot-nginx
```

`openh264` comes from the `fedora-cisco-openh264` repository, which Fedora
normally enables. Without it ffmpeg still lists the encoder but only has a stub
behind it, and every transcode fails. Check that it really encodes; this prints
nothing when it works:

```bash
ffmpeg -v error -f lavfi -i testsrc=d=1 -c:v libopenh264 -f null -
```

> **Other distributions:** the `ffmpeg` package of Debian and Ubuntu has the other
> encoder, `libx264`, and works as it is. Atomiser tries both at startup and logs
> which one it uses. With neither, set `TRANSCODE_VIDEOS=false`, which serves each
> upload as it is.

If you plan to use `firewalld`, keep it enabled; the firewall section below opens ports 80 and 443.

---

## Install a package

Every merge to `main` that passes the tests replaces the packages of the rolling release [`latest`](https://github.com/OMG-Software/Atomiser/releases/tag/latest). They are for 64-bit x86 only.

| System | Package | Tested on |
|---|---|---|
| Ubuntu | `atomiser-ubuntu-amd64.deb` | 24.04, 26.04 |
| Debian | `atomiser-debian-amd64.deb` | 12, 13 |
| Fedora | `atomiser-fedora-x86_64.rpm` | 44 |
| RHEL and its rebuilds | `atomiser-rhel-x86_64.rpm` | AlmaLinux 9, 10 |

A package

- creates the system user and group `atomiser`, which cannot log in;
- installs the program to `/opt/atomiser`, with `data` and `uploads` owned by that user;
- creates `/etc/atomiser/atomiser.env`, readable by root only, with production settings;
- installs, enables and starts the service `atomiser`, which runs as that user;
- on Fedora and RHEL, installs an SELinux module that lets nginx use the service's socket.

**Ubuntu and Debian** (put `debian` in the file name on Debian):

```bash
curl -fLO https://github.com/OMG-Software/Atomiser/releases/download/latest/atomiser-ubuntu-amd64.deb
curl -fLO https://github.com/OMG-Software/Atomiser/releases/download/latest/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
sudo apt install ./atomiser-ubuntu-amd64.deb
```

**Fedora:**

```bash
curl -fLO https://github.com/OMG-Software/Atomiser/releases/download/latest/atomiser-fedora-x86_64.rpm
curl -fLO https://github.com/OMG-Software/Atomiser/releases/download/latest/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
sudo dnf install ./atomiser-fedora-x86_64.rpm
```

**RHEL** has no ffmpeg of its own, so first add [EPEL](https://docs.fedoraproject.org/en-US/epel/getting-started/) and the CodeReady Builder repository that it needs (`sudo crb enable`). On **RHEL 10** the ffmpeg in EPEL comes without a working H.264 encoder; take the one from [RPM Fusion](https://rpmfusion.org/Configuration) instead, before you install Atomiser:

```bash
sudo dnf install https://mirrors.rpmfusion.org/free/el/rpmfusion-free-release-10.noarch.rpm
sudo dnf install ffmpeg
```

Then install `atomiser-rhel-x86_64.rpm` in the same way as on Fedora.

The packages are not signed. The checksums catch a damaged download, not a tampered release.

### After installing

1. Set `WEBAUTHN_RP_ID` and `SITE_URL` in `/etc/atomiser/atomiser.env`, look through the other settings ([section 3](#3-configure-the-environment)), and run `sudo systemctl restart atomiser`.
2. Create the first account ([section 4](#4-bootstrap-the-first-configurator)).
3. Continue with [section 6](#6-open-the-firewall): firewall, certificate and nginx. Skip [section 9](#9-selinux).

On Debian and Ubuntu, `certbot` and `python3-certbot-nginx` are the packages for the certificate, renewal is already switched on (skip the `certbot-renew.timer` command), and SELinux is not used unless you set it up yourself; the packages do not cover that. Debian 12, Ubuntu 24.04 and RHEL 9 have an nginx older than 1.25.1: change the `http2` lines in `atomiser.conf` as its comment says.

### Upgrading and removing

Download and install the new package in the same way, after a [backup](#backups). It keeps your settings, upgrades the database and restarts the service, unless you have stopped or disabled it. If the default settings have changed, the new ones are put next to yours as `atomiser.env.rpmnew` on Fedora and RHEL; on Debian and Ubuntu `apt` asks, and the default is to keep yours.

The release holds only the newest build. The packages of earlier merges can be downloaded for 90 days by anyone signed in to GitHub, from the `CI` run of that merge under [Actions](https://github.com/OMG-Software/Atomiser/actions/workflows/ci.yml?query=branch%3Amain).

Removing the package, even with `apt purge`, leaves `/opt/atomiser/data`, `/opt/atomiser/uploads` and the user `atomiser` in place. It does remove the SELinux module. Delete them yourself if you no longer need the videos.

### Moving a manual install to the package

Install the package over it. Your settings, database and uploads stay as they are. Then remove the hand-copied unit files, which would otherwise hide the packaged ones; first move any changes of yours to a drop-in with `sudo systemctl edit atomiser`:

```bash
sudo rm -f /etc/systemd/system/atomiser.service /etc/systemd/system/atomiser-worker.service
sudo systemctl daemon-reload
sudo systemctl enable atomiser        # and atomiser-worker, if you use it
sudo systemctl restart atomiser
```

SELinux rules that you added by hand do no harm next to those of the package.

---

## 1. Create the application user

Atomiser should run as an unprivileged user.

```bash
sudo useradd --system --no-create-home --home-dir /opt/atomiser --shell /usr/sbin/nologin atomiser
```

---

## 2. Install Atomiser

### Build the archive on your development machine

From the project root on your **development** machine:

```bash
make dist                   # dist/atomiser-linux-amd64.tar.gz and its .sha256
make dist GOARCH=arm64      # for an ARM server
```

The archive holds the binary, the nginx and systemd files, `.env.example`, `LICENSE` and this guide. The build lists those files by name, so secrets and runtime data in your checkout can never end up in it, and extracting it over an install never touches the database, the uploads or `/etc/atomiser/atomiser.env`.

### Transfer and extract on the server

```bash
scp dist/atomiser-linux-amd64.tar.gz* root@server:/tmp/
```

On the server:

```bash
(cd /tmp && sha256sum -c atomiser-linux-amd64.tar.gz.sha256)
sudo mkdir -p /opt/atomiser
sudo tar -xzf /tmp/atomiser-linux-amd64.tar.gz -C /opt/atomiser --strip-components=1 --no-same-owner
sudo restorecon -R /opt/atomiser/bin
```

`restorecon` matters on Fedora: it gives the binary the SELinux type that lets systemd start it in the right domain.

Create the data directories. Only these belong to the `atomiser` user; the binary stays owned by root, so the service cannot modify its own code.

```bash
sudo mkdir -p /opt/atomiser/data /opt/atomiser/uploads
sudo chown -R atomiser:atomiser /opt/atomiser/data /opt/atomiser/uploads
sudo chmod 700 /opt/atomiser/data
```

The database holds password hashes and TOTP secrets, so nobody else needs to read `data`. nginx serves finished videos from `uploads`, so that one must stay readable.

Do **not** create `/run/atomiser` by hand. `/run` is a tmpfs that is emptied on every boot, so a manually created directory disappears after the first reboot. The unit's `RuntimeDirectory=atomiser` has systemd create it, owned by the `atomiser` user, each time the service starts.

---

## 3. Configure the environment

Create the production environment file. Keep it in `/etc/atomiser`, separate from the application, and readable by root only: systemd reads it before it drops privileges.

```bash
sudo mkdir -p /etc/atomiser
sudo cp /opt/atomiser/.env.example /etc/atomiser/atomiser.env
sudo chmod 600 /etc/atomiser/atomiser.env
sudo nano /etc/atomiser/atomiser.env
```

Minimum required values:

```ini
ENV=production
DATABASE_PATH=/opt/atomiser/data/atomiser.db
UPLOAD_DIR=/opt/atomiser/uploads
MAX_UPLOAD_MB=500

# The unix socket nginx connects to. HOST and PORT are ignored when this is set.
LISTEN_SOCKET=/run/atomiser/atomiser.sock

# Must match your public domain, or passkeys will not work.
WEBAUTHN_RP_ID=example.com

# Required as soon as SMTP is enabled: every emailed link is built from this.
SITE_URL=https://example.com
```

`LISTEN_SOCKET`, `WEBAUTHN_RP_ID`, and the database/upload paths are the most important changes from the development defaults. `.env.example` describes every setting.

`SECRET_KEY` is optional. Sessions and tokens are random values checked against the database, so nothing breaks without it. When set, it keeps the passkey sign-in form from revealing across restarts which accounts exist. Any long random value will do (`openssl rand -base64 32`), and changing it signs nobody out.

### Transcoding

Transcoding runs as a durable job queue, so a restart mid-transcode resumes on
the next start instead of stranding the video. Relevant settings:

```ini
# Videos transcoded at once. 1 keeps ffmpeg from starving the web app.
TRANSCODE_CONCURRENCY=1

# Retries before a video is marked failed for good.
TRANSCODE_MAX_ATTEMPTS=3

# Delete the original upload once every rendition has succeeded. The original is roughly
# as large as all renditions combined and is never served, so keeping it about
# doubles storage per video.
KEEP_RAW_UPLOADS=false
```

Overlapping processes are safe. A claimed job carries a lease
(`TRANSCODE_LEASE_SECONDS`, default 120) that its worker renews every third of
that period while ffmpeg runs, and recovery reclaims only jobs whose lease has
lapsed. So a rolling restart, or a worker unit running alongside the web app,
cannot hand the same video to two ffmpeg processes. Raise the lease if a worker
can be paused long enough — heavy swapping, a suspended VM — to miss several
renewals; the only cost of a longer lease is a slower pickup after a genuine
crash. Lapsed leases are looked for at startup and then regularly, by every
running worker, so one process recovers the work of another that died. The email
queue uses the same scheme via `EMAIL_LEASE_SECONDS`.

> **Note:** with `KEEP_RAW_UPLOADS=false` a failed transcode can only be retried
> while the original is still on disk — which it is, because the original is
> deleted only after every rendition has succeeded. Once that has happened there
> is nothing to reprocess, and a retry is refused.

### Separate worker process

On a busy site you can move transcoding and email off the web service entirely.
`atomiser worker` runs only the workers, and `nginx/atomiser-worker.service` is
a unit for it. Both processes share the same SQLite database, and the way jobs
are claimed means two workers never take the same one.

Each process obeys its own `RUN_*` settings, so the two units need opposite
values:

| | Web service | Worker unit |
|---|---|---|
| `RUN_TRANSCODE_WORKER` | `false` | `true` |
| `RUN_EMAIL_WORKER` | `false` | `true` |

Set both to `false` in `/etc/atomiser/atomiser.env`, then put the worker's
values in a second file, which the worker unit reads after the shared one:

```bash
printf 'RUN_TRANSCODE_WORKER=true\nRUN_EMAIL_WORKER=true\n' | sudo tee /etc/atomiser/worker.env
sudo cp /opt/atomiser/nginx/atomiser-worker.service /etc/systemd/system/   # not with a package, which has it
sudo systemctl daemon-reload
sudo systemctl restart atomiser
sudo systemctl enable --now atomiser-worker
```

To move only one of them, leave that one `false` in the shared file and `true`
in `worker.env`, and the other the reverse. If a worker is `false` everywhere,
its queue silently grows. `atomiser worker` refuses to start when both are
`false` for it.

### Rate limiting

The nginx `limit_req` zones are the first line of defence, but the app
also throttles the auth endpoints itself, so protection survives a proxy
misconfiguration or a move to a different front end:

```ini
RATE_LIMIT_ENABLED=true
RATE_LIMIT_WINDOW_SECONDS=900
LOGIN_MAX_FAILURES_PER_EMAIL=8
LOGIN_MAX_FAILURES_PER_IP=25
LOCKOUT_MINUTES=15
```

The IP threshold is deliberately much higher than the email one, because a
household or office behind one NAT address shares it.

> **Important:** the IP-keyed limit is only meaningful if the app sees the real
> client address. It takes that from `X-Real-IP`, which nginx overwrites on every
> request (the shipped config does this), and falls back to the last entry of
> `X-Forwarded-For`. Both headers are believed only when the connection comes over
> the unix socket or loopback; from anywhere else they are ignored, because a
> client could forge them. If nginx itself sits behind a CDN, see
> [Running behind a CDN](#15-optional-running-behind-a-cdn-or-another-reverse-proxy).

### Email (optional)

Leave `SMTP_HOST` blank to run with no mail at all — invites are copy-paste
links and passwords are reset by an admin. Setting both
`SMTP_HOST` and `SMTP_FROM` additionally enables emailed invites and
self-service password reset:

```ini
SMTP_HOST=smtp.example.com
SMTP_PORT=587
SMTP_USERNAME=atomiser@example.com
SMTP_PASSWORD=<app-password>
SMTP_FROM=Atomiser <atomiser@example.com>
SMTP_STARTTLS=true
SMTP_SSL=false
PASSWORD_RESET_TTL_MINUTES=60
```

Use port 465 with `SMTP_SSL=true` and `SMTP_STARTTLS=false` for implicit TLS.

Mail never falls back to clear text by itself:

- With `SMTP_STARTTLS=true`, sending fails if the server does not offer STARTTLS.
- With both options `false`, mail goes out unencrypted, which is meant for a
  relay on the same machine or a trusted network that needs no login. If
  `SMTP_USERNAME` is set as well, sending fails unless the server is reached over
  loopback, so that the password never crosses a network in the clear.

> **`SITE_URL` is required once SMTP is on.** Every link that goes into an email
> is built from it. The only other source of a hostname is the request's `Host`
> header, which the client controls and the shipped nginx config forwards
> verbatim — a password reset link built that way is a host-header injection:
> an attacker requests a reset for someone else with `Host: evil.test`, and the
> victim is emailed a genuine token pointing at the attacker's domain. With SMTP
> enabled and `SITE_URL` unset, password recovery is refused, invites cannot be
> emailed, notifications are skipped, and the admin dashboard shows a warning.

Send yourself a test invite from `/invites/` after enabling this; delivery
failures are logged to the journal and never lose the invite, since the link is
still shown on screen.

> **Password reset emails go through the queue worker.** `/auth/forgot` writes
> the message to `email_queue` and returns immediately rather than waiting on
> SMTP — an inline send makes the response measurably slower for a registered
> address than an unknown one, which is enough to enumerate accounts. The
> practical consequence is that `RUN_EMAIL_WORKER=false` with no separate worker
> process means reset emails are written but never delivered. Leave the worker
> enabled somewhere. Transactional mail is sent ahead of bulk notifications, so
> a large fan-out cannot delay a reset link.

### New-video notifications

With SMTP configured, members are emailed whenever a video finishes processing
and is visible to the site. They are subscribed by default and can opt out from
their profile or from the unsubscribe link in any notification.

```ini
NOTIFY_NEW_VIDEOS=true
EMAIL_BATCH_SIZE=20
EMAIL_POLL_SECONDS=10
EMAIL_MAX_ATTEMPTS=3
EMAIL_RETRY_MINUTES=5
EMAIL_RETENTION_DAYS=30
```

> **`SITE_URL` is required for this feature, not optional.** The sending worker
> runs outside any HTTP request, so there is no `Host` header to fall back on.
> With it unset, notifications are skipped rather than sent with broken links,
> an error is logged, and the admin dashboard shows a warning.

Messages go through the `email_queue` table rather than being sent inline, so a
fan-out to a large membership never blocks a transcode, a failed send retries
with an exponential backoff, and a send cut short by a restart or crash resumes
once a worker is running again.
`EMAIL_BATCH_SIZE` bounds how many messages go out per pass over one SMTP
connection — lower it if your provider rate-limits you.

The admin dashboard reports subscriber count and queued/sent/failed totals, and
lists undeliverable messages with the SMTP error. To inspect the queue directly:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
    "SELECT id, to_address, status, attempts, last_error FROM email_queue ORDER BY id DESC LIMIT 20;"
```

Like transcoding, the email worker can run in its own process: see
[Separate worker process](#separate-worker-process).

---

## 4. Bootstrap the first Configurator

The `bootstrap` command creates the first administrator. It works only once; if a Configurator already exists it exits without changing anything.

Run it with the same user and settings as the service, so that it finds the same database:

```bash
sudo systemd-run --pipe --wait --collect --quiet \
    -p User=atomiser -p WorkingDirectory=/opt/atomiser \
    -p EnvironmentFile=/etc/atomiser/atomiser.env \
    /opt/atomiser/bin/atomiser bootstrap --email admin@example.com --name "Site Admin"
```

It prints a one-time password. Log in as soon as the site is live and change it. To choose the password yourself, add `ATOMISER_BOOTSTRAP_PASSWORD` to the environment file for this one command and remove it afterwards; it is deliberately not a command-line option, which other users could read in the process list.

The bootstrap account has the Configurator role, is marked as the bootstrap user, and cannot be demoted or deleted through the admin UI.

---

## 5. Install the systemd service

Copy the provided unit file:

```bash
sudo cp /opt/atomiser/nginx/atomiser.service /etc/systemd/system/atomiser.service
sudo systemctl daemon-reload
sudo systemctl enable --now atomiser
```

Check that it started cleanly. The journal should end with `listening` and the socket path:

```bash
sudo systemctl status atomiser
sudo journalctl -u atomiser -n 50 --no-pager
```

The service uses `Type=exec`. Do not switch it to `Type=notify`: Atomiser does not send the systemd readiness notification, so the unit would sit in `activating` until the start timeout kills it.

Stopping is graceful. On `systemctl stop` the app finishes open requests for up to 10 seconds, then stops its workers and hands an unfinished transcode back to the queue without counting it as a failed attempt. `KillMode=mixed` in the unit is part of this: it leaves ffmpeg for the app to stop.

The unit also confines the service: it can write only to `data` and `uploads`, has no capabilities and no access to devices, and is limited to ordinary system calls. Everything there applies to ffmpeg too. If you want ffmpeg to use a GPU, that needs `PrivateDevices=true` removed as well as a code change.

---

## 6. Open the firewall

If `firewalld` is running, allow HTTP and HTTPS traffic:

```bash
sudo firewall-cmd --permanent --add-service=http
sudo firewall-cmd --permanent --add-service=https
sudo firewall-cmd --reload
```

Verify with:

```bash
sudo firewall-cmd --list-services
```

---

## 7. Obtain TLS certificates

Do this before installing the site config, which refers to the certificate files: nginx refuses to load a config whose certificates do not exist yet.

```bash
sudo systemctl enable --now nginx
sudo certbot certonly --nginx -d example.com --deploy-hook "systemctl reload nginx"
sudo systemctl enable --now certbot-renew.timer
```

`certonly` leaves the nginx configuration alone. The deploy hook is remembered and makes nginx pick up each renewed certificate.

---

## 8. Configure nginx

Fedora uses `/etc/nginx/conf.d/` for site snippets rather than Debian's `sites-available/sites-enabled` pattern. Copy the config, replace the domain, and check it:

```bash
sudo cp /opt/atomiser/nginx/atomiser.conf /etc/nginx/conf.d/atomiser.conf
sudo sed -i 's/example\.com/your.domain/g' /etc/nginx/conf.d/atomiser.conf
sudo nginx -t
sudo systemctl reload nginx
```

Review `/etc/nginx/conf.d/atomiser.conf` before enabling it. The most important details to verify are:

- `server_name` matches your domain, and the `ssl_certificate` and `ssl_certificate_key` paths exist.
- `client_max_body_size` is a little above `MAX_UPLOAD_MB`. Note: if the site is behind **Cloudflare**, Cloudflare's own per-request body cap (100 MB on Free/Pro, 200 MB Business, 500 MB+ Enterprise) is enforced *before* nginx — nginx's limit only matters once traffic is past Cloudflare. Large uploads use chunked upload (see below), so each request is well under any of these limits.
- The `/upload` config has **two** locations: `location = /upload` (the page + single-shot fallback, rate-limited) and `location /upload/` (the chunked endpoints `/upload/chunk` and `/upload/complete`, *not* rate-limited because a large file is many sequential chunks). Don't collapse them back into one `location /upload` with the tight rate limit, or chunked uploads will be throttled to 10 r/m and stall.
- The `/internal/` location is marked `internal`, is **not** reachable from the internet, and its `alias` matches `UPLOAD_DIR`.
- `/static/` is **proxied**, not aliased to a directory. Static files are part of the binary.
- The unix socket path matches `LISTEN_SOCKET`.
- `http2 on;` needs nginx 1.25.1 or newer. Fedora has it; for an older nginx, see the comment in the file.

### Cloudflare and large uploads

If the domain is proxied through Cloudflare (orange-cloud DNS), Cloudflare caps each HTTP request body at **100 MB** on the Free/Pro plan — well below a typical video. Atomiser handles this with **chunked upload**: the browser splits the file into 50 MB chunks and POSTs each to `/upload/chunk`, then calls `/upload/complete` to validate and transcode (see `web/static/js/upload.js` and `internal/videos` in the source). This works through Cloudflare Free with no plan upgrade and no origin-IP exposure. The single-shot `/upload` route is kept as the no-JS / small-file fallback.

### WebAuthn / passkey origin

Passkeys are bound to the site's origin, which Atomiser takes from its settings, never from request headers. The browser must reach the site as `https://` followed by the domain in `WEBAUTHN_RP_ID`. If the site lives on a subdomain of that domain, for example `videos.example.com` with `WEBAUTHN_RP_ID=example.com`, set `SITE_URL` to the full address so that this origin is accepted too.

---

## 9. SELinux

The Fedora and RHEL packages do this for you, with the module in `/usr/share/selinux/packages/atomiser.cil`. `sudo semodule -l | grep atomiser` shows whether it is installed.

Fedora 44 defaults to enforcing SELinux. Two things need permission: nginx reading finished videos, which the default labels under `/opt` already allow, and nginx connecting to Atomiser's unix socket, which the stock policy does not. No boolean covers the socket (`httpd_can_network_connect` is about TCP), so label the socket directory and add one rule:

```bash
sudo restorecon -R /opt/atomiser

# Label the socket so that nginx may use it. systemd applies this each time it
# creates /run/atomiser.
sudo semanage fcontext -a -t httpd_var_run_t '/run/atomiser(/.*)?'

# Allow nginx to connect to a service running in systemd's default domain.
echo '(allow httpd_t unconfined_service_t (unix_stream_socket (connectto)))' > /tmp/atomiser_nginx.cil
sudo semodule -i /tmp/atomiser_nginx.cil

sudo systemctl restart atomiser
ls -Z /run/atomiser/        # atomiser.sock should show httpd_var_run_t
```

If something is still blocked, nginx answers 502 and logs `Permission denied` for the socket. List the denials before allowing anything else:

```bash
sudo ausearch -m avc -ts recent
```

Create a further module only for a denial you understand: `ausearch -m avc -ts recent | audit2allow -M atomiser_local` writes one for you to read and then install with `semodule -i atomiser_local.pp`.

---

## 10. Final checks

Open the site in a browser:

```
https://example.com/
```

Confirm:

- The login page loads over HTTPS, with its theme.
- You can log in with the bootstrap account.
- You can create an invite and register a second account.
- Uploading a video succeeds and the feed/player work.
- `https://example.com/internal/` answers 404.

Test the health endpoint:

```bash
curl https://example.com/healthz
```

---

## 11. Upgrading from the Python version

Versions of Atomiser before the Go rewrite ran on Python, uvicorn and a virtual environment. This section replaces that installation in place.

**What carries over.** The existing database is used as it is. On its first start the new version adds any table or column that is missing, in a single transaction: either the whole upgrade happens or the file is left exactly as it was. Existing rows are not rewritten. The uploads directory is the same too. Passwords, two-factor codes, signed-in sessions, invites, roles, videos and the audit log all keep working, and nobody has to sign in again.

**What does not.** Only passkeys: they never worked in the Python version, so there are none worth keeping. Users who want one add it afresh under *Passkeys* in their account.

**What changes on the server.** Three files: the environment file, the systemd unit and the nginx site. All three matter:

- The app opens the unix socket itself, so it needs `LISTEN_SOCKET`.
- The old unit starts uvicorn.
- The old nginx site serves `/static/` from `/opt/atomiser/app/static/`. If that stays, visitors keep getting the **old theme** from the leftover files, against new pages.

The steps assume the layout this guide has always used: `/opt/atomiser`, `/etc/atomiser/atomiser.env` and the `atomiser` user.

### Step 1. Rehearse on a copy (optional)

You can try the database upgrade on any machine without touching the live site. Take a copy with SQLite's backup command, which is safe while the service runs:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db ".backup '/opt/atomiser/data/rehearsal.db'"
```

Move it to an empty directory on a machine with the new binary, and run there:

```bash
DATABASE_PATH=./rehearsal.db UPLOAD_DIR=./uploads ./atomiser migrate
```

It prints `Database is up to date.` when the upgrade succeeded. Delete the copies afterwards: they contain password hashes and TOTP secrets.

### Step 2. Stop the service and back up

```bash
sudo systemctl stop atomiser
sudo mkdir -p /root/atomiser-before-go
sudo tar -czf /root/atomiser-before-go/data.tar.gz /opt/atomiser/data /opt/atomiser/uploads /etc/atomiser
sudo cp /etc/systemd/system/atomiser.service /root/atomiser-before-go/
sudo cp /etc/nginx/conf.d/atomiser.conf /root/atomiser-before-go/
```

Stopping first matters: the database runs in WAL mode, so copying the file while it is in use can capture a torn state. If the uploads are too large to archive here, leave them out only if you have another backup of them. If you run a separate Python worker unit, stop, disable and back up that one as well.

### Step 3. Install the new version

Follow [Install Atomiser](#2-install-atomiser), skipping the user, which exists. The binary goes to `/opt/atomiser/bin/`, next to the old `app/` and `venv/` directories. Leave those alone for now; they are your way back.

The old guide made the `atomiser` user own all of `/opt/atomiser`. Take that back for the directory itself, so that the service cannot replace its own binary:

```bash
sudo chown root:root /opt/atomiser
```

Check that ffmpeg can encode, as shown under [What you need](#what-you-need). The Python version used the same encoder, so on the same machine it should.

### Step 4. Update the environment file

Add one line to `/etc/atomiser/atomiser.env`:

```ini
LISTEN_SOCKET=/run/atomiser/atomiser.sock
```

Everything else keeps its name and meaning. While you are there:

| Setting | What to check |
|---|---|
| `DATABASE_PATH`, `UPLOAD_DIR` | Must point at the existing data. Relative paths start from `/opt/atomiser`. With a wrong path the app starts with a new, empty database. |
| `WEBAUTHN_RP_ID` | Your domain alone, such as `example.com`. Anything else, such as a URL, disables passkeys and logs an error at startup; password sign-in keeps working. |
| `SITE_URL` | Required as soon as `SMTP_HOST` is set. Without it password recovery is refused and no notification is sent. |
| `SMTP_STARTTLS`, `SMTP_SSL` | **Mail stops** if both are `false`, `SMTP_USERNAME` is set and the server is on another machine: the password is no longer sent unencrypted. Turn on the one your server supports, `SMTP_STARTTLS=true` (port 587) or `SMTP_SSL=true` (port 465). A relay without a login is not affected. |
| `SECRET_KEY` | Keep it. It is optional now; see section 3. |

If the site last ran a version **without** the job queue, read [step 8](#step-8-coming-from-an-early-python-version) before you continue.

### Step 5. Replace the systemd unit

```bash
sudo cp /opt/atomiser/nginx/atomiser.service /etc/systemd/system/atomiser.service
sudo systemctl daemon-reload
sudo systemctl enable --now atomiser
sudo journalctl -u atomiser -n 50 --no-pager
```

Carry over any changes you made to the old unit, except `ExecStart`, `ExecReload` and the `PATH` for the virtual environment. The journal should show `listening` with the socket path. If you used a separate Python worker, replace it as described in [Separate worker process](#separate-worker-process).

If the start fails, the journal says why. An error that begins with `upgrading the database` means that the upgrade was undone and the database is as it was. After any other error the database may already be upgraded. That does no harm: the Python version can still open it.

### Step 6. Replace the nginx site

Start from the shipped file and put your own values back in, rather than editing the old one:

```bash
sudo cp /opt/atomiser/nginx/atomiser.conf /etc/nginx/conf.d/atomiser.conf
sudo sed -i 's/example\.com/your.domain/g' /etc/nginx/conf.d/atomiser.conf
sudo diff /root/atomiser-before-go/atomiser.conf /etc/nginx/conf.d/atomiser.conf
sudo nginx -t && sudo systemctl reload nginx
```

In the diff, look for certificate paths, a changed upload limit and anything else you had customised. If you prefer to keep your old file, the one change it must have is the static location: remove the `alias` and `expires` lines and proxy it like everything else.

Behind Cloudflare or another proxy, also set up the real client address. This is new: the app now ignores addresses a client could have forged, so without it all visitors appear to come from the proxy and share its sign-in throttle. See [Running behind a CDN](#15-optional-running-behind-a-cdn-or-another-reverse-proxy).

SELinux needs nothing new if nginx could reach the socket before: the new binary runs in the same domain. If you get a 502, apply the [SELinux section](#9-selinux).

### Step 7. Verify

```bash
curl https://example.com/healthz
```

- A browser that was signed in still is, and the pages show the new theme.
- Signing in with a password works, including for an account with two-factor codes.
- An old video plays, and jumping around in it works.
- A new upload is transcoded.
- If you use email, a test invite from `/invites/` arrives.
- The admin dashboard shows the expected users and videos.

To see that no accounts or videos were lost, compare these counts with the same query on the backup:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
    "SELECT (SELECT COUNT(*) FROM users), (SELECT COUNT(*) FROM videos);"
```

### Step 8. Coming from an early Python version

Skip this if your Python version already had the transcode queue and email notifications, which you can tell from the backup: its database has a `transcode_jobs` table.

Three things change *behaviour* compared with those early versions.

**Originals are deleted.** `KEEP_RAW_UPLOADS` defaults to `false`. Originals of finished videos already on disk are left alone, but every *future* transcode deletes its original once all of its renditions have succeeded. If one fails for good, the video is published without it, the original stays, and the admin video list marks it "incomplete" and offers a retry, which makes only the missing qualities while the video stays available. Set it to `true` to keep them. Once an original is purged the admin "retry" button cannot reprocess that video.

**A backlog may announce itself.** Early versions lost a transcode whenever the service restarted, so there are usually several videos stranded in `uploading`. The new version finds and transcodes them, which is the point, but a finished transcode also **emails every member**, announcing weeks-old uploads. If SMTP is configured, set `NOTIFY_NEW_VIDEOS=false` before the first start, let the admin dashboard show the queue draining, then mark everything as already announced:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
    "UPDATE videos SET notified_at = CURRENT_TIMESTAMP WHERE notified_at IS NULL;"
```

Then set `NOTIFY_NEW_VIDEOS=true` and restart. This also prevents an old *private* video from announcing itself later if someone makes it public. Every existing member is subscribed by default; they can opt out from their profile or from the link in any message.

**Storage totals start low.** The size of an original is recorded at upload, so it is empty for older videos and the dashboard under-reports them. Nothing is broken. To fill it in from what is on disk:

```bash
DB=/opt/atomiser/data/atomiser.db
sudo -u atomiser sqlite3 -separator ' ' "$DB" \
    "SELECT id, raw_path FROM videos WHERE raw_path IS NOT NULL AND raw_size_bytes IS NULL;" |
while read -r id path; do
    # An original that has already been purged has no size to record.
    size=$(sudo stat -c %s "$path" 2>/dev/null </dev/null) || continue
    echo "UPDATE videos SET raw_size_bytes = $size WHERE id = $id;"
done > /tmp/sizes.sql
sudo -u atomiser sqlite3 "$DB" < /tmp/sizes.sql
```

### Rolling back

The upgrade only ever adds tables, and columns that are nullable or have a default, and the new version writes the same formats as the old one. So the Python version can open the upgraded database, and rolling back needs no database surgery and no restore, just the old unit and the old nginx site:

```bash
sudo systemctl stop atomiser
sudo cp /root/atomiser-before-go/atomiser.service /etc/systemd/system/
sudo cp /root/atomiser-before-go/atomiser.conf /etc/nginx/conf.d/
sudo systemctl daemon-reload
sudo systemctl start atomiser
sudo nginx -t && sudo systemctl reload nginx
```

The old code in `/opt/atomiser/app` and `/opt/atomiser/venv` is still there, and the extra line in the environment file does no harm. Restore the backup only if files are damaged; anything added since would be lost. Passkeys added in the meantime do not work in the Python version, so those users sign in with their password. An early Python version also does not process `transcode_jobs` or `email_queue`; what is waiting there resumes when you roll forward again.

### Optional last step: remove the Python files

Only when the new version has run to your satisfaction, because this removes the quick way back:

```bash
cd /opt/atomiser && sudo rm -rf app venv scripts db requirements.txt
```

This does **not** include `data` and `uploads`: keep those two. Python itself can stay; Fedora and certbot need it.

---

## 12. Maintenance

### Update the application

If you installed a package, see [Upgrading and removing](#upgrading-and-removing). Otherwise build a fresh archive on your development machine and transfer it to the server:

```bash
# dev machine
make dist
scp dist/atomiser-linux-amd64.tar.gz* root@server:/tmp/
```

```bash
# server
(cd /tmp && sha256sum -c atomiser-linux-amd64.tar.gz.sha256)
sudo cp /opt/atomiser/bin/atomiser /opt/atomiser/bin/atomiser.previous
sudo tar -xzf /tmp/atomiser-linux-amd64.tar.gz -C /opt/atomiser --strip-components=1 --no-same-owner
sudo restorecon -R /opt/atomiser/bin
sudo systemctl restart atomiser        # and atomiser-worker, if you use it
```

Replacing the binary while it runs is safe: the running process keeps the old file until the restart. Compare the unit and nginx files in `/opt/atomiser/nginx/` with the installed ones after an update; they are not copied automatically.

Always back up the database before a major update (see below). To roll back, restore `atomiser.previous` and restart.

### Update the operating system

```bash
sudo dnf update -y
sudo systemctl restart atomiser
```

### Database migrations

Migrations are part of the binary and run on every start, so a normal service restart applies new schema changes. They are idempotent and run in one transaction. `atomiser migrate` does the same and exits.

Back up the database before major updates. The database runs in WAL mode, so use
SQLite's own backup command rather than `cp`, which can capture a torn state
while the service is writing:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
    ".backup '/opt/atomiser/data/atomiser.db.bak.$(date +%F)'"
```

A plain `cp` is only safe with the service stopped.

### Backups

Back up at least these items regularly:

- `/opt/atomiser/data/` — the SQLite database (users, sessions, invites, videos metadata). Take a `.backup` first, as above, and back up that file: a file-level copy of the live database can be torn.
- `/opt/atomiser/uploads/` — raw and transcoded video files.
- `/etc/atomiser/` — configuration, including the SMTP password.

A simple rsync example, run after the `.backup` command:

```bash
sudo rsync -a --delete /opt/atomiser/data /opt/atomiser/uploads /etc/atomiser /backups/atomiser/
```

Old `.bak` files stay in `data/` until you delete them.

### Log rotation

Atomiser logs to the systemd journal, one line per request, without query strings, because those can contain invite and reset tokens. Configure log retention if desired:

```bash
sudo mkdir -p /etc/systemd/journald.conf.d
printf '[Journal]\nMaxFileSec=1week\nSystemMaxUse=500M\n' | sudo tee /etc/systemd/journald.conf.d/retention.conf
sudo systemctl restart systemd-journald
```

This applies to the whole system journal, not only to Atomiser.

---

## 13. Security hardening checklist

- [ ] `ENV=production` is set (this marks cookies `Secure` and enables HSTS).
- [ ] `/etc/atomiser/atomiser.env` is readable by root only.
- [ ] `WEBAUTHN_RP_ID` matches the public domain.
- [ ] nginx only serves HTTPS and redirects HTTP to HTTPS.
- [ ] The `/internal/` nginx location cannot be reached directly.
- [ ] File uploads are limited in size (`client_max_body_size` / `MAX_UPLOAD_MB`).
- [ ] The `atomiser` user owns only `data` and `uploads`, and cannot log in or escalate.
- [ ] `/opt/atomiser/data` has mode 700.
- [ ] `firewalld` allows only HTTP/HTTPS (and SSH).
- [ ] SELinux is enforcing, with only the rules from section 9 added.
- [ ] The server OS, nginx, and ffmpeg are kept up to date with `dnf`, and Atomiser is rebuilt with a current Go release from time to time: its libraries are compiled in, so `dnf` does not patch them.
- [ ] Backups are automated and tested.
- [ ] The bootstrap password was changed after first login.

---

## 14. Troubleshooting

### Service fails to start

```bash
sudo journalctl -u atomiser -n 100 --no-pager
```

Common causes:

- `status=203/EXEC`: `/opt/atomiser/bin/atomiser` is missing, not executable, built for another architecture, or has the wrong SELinux label (`sudo restorecon -R /opt/atomiser/bin`).
- Missing or unreadable `/etc/atomiser/atomiser.env`.
- `must be a whole number`: a numeric setting contains something else. The message names it.
- `status=226/NAMESPACE`: a `ReadWritePaths=` entry (`/opt/atomiser/data` or `/opt/atomiser/uploads`) does not exist.
- `LISTEN_SOCKET ... exists and is not a socket`: another file is in the way at that path.
- `upgrading the database`: the rest of the message says which step failed. The database was not changed.
- SELinux is blocking access; check `sudo ausearch -m avc -ts recent`.

### nginx returns 502 Bad Gateway

- Confirm the service is running: `sudo systemctl status atomiser`.
- Check where it listens. If the journal says `listening address=127.0.0.1:8000`, then `LISTEN_SOCKET` is not set in the environment file.
- Check that the unix socket exists and nginx can reach it:
  ```bash
  ls -laZ /run/atomiser/
  sudo -u nginx stat /run/atomiser/atomiser.sock
  ```
  On Fedora the nginx worker process runs as the `nginx` user, not `www-data`.
- Verify the socket path in the nginx `upstream` block matches `LISTEN_SOCKET`.
- `Permission denied` for the socket in `/var/log/nginx/error.log` means SELinux: see [section 9](#9-selinux).

### Videos or thumbnails return 404 or 403 from nginx

The app has authorised the request, but nginx cannot serve the file. Check that the `alias` in `location /internal/` is your `UPLOAD_DIR` with a trailing slash, that `/opt/atomiser/uploads` and the directories in it can be entered by other users (`namei -l` shows each level), and that the files have their default SELinux label (`sudo restorecon -R /opt/atomiser/uploads`).

### Passkey registration fails

- Ensure the browser sees `https://example.com` and not an IP or local address.
- Confirm `WEBAUTHN_RP_ID` equals exactly the domain portion (`example.com`, not `https://...`, no port). If it does not, the journal shows `passkeys are disabled` at startup and the site says passkeys are not available.
- Check that `SITE_URL`, if set, is the address in the browser and lies on that domain. A mismatch is logged at startup as `passkeys will not work`.
- Passkeys registered with the Python version cannot be used. Remove the entry and add the passkey again.

### Uploads fail or videos do not transcode

- Look for `ready to transcode` in the journal after a start; it names the encoder in use. `videos cannot be transcoded` means that ffmpeg is missing or has no working H.264 encoder, and gives the reason for each one tried. On RHEL 10 see [Install a package](#install-a-package). Once ffmpeg is fixed, use the retry button; no restart is needed.
- Verify that ffmpeg works and can encode. The last command prints nothing when all is well (use `libx264` on Debian and Ubuntu):
  ```bash
  sudo -u atomiser ffmpeg -version
  sudo -u atomiser ffprobe -version
  sudo -u atomiser ffmpeg -v error -f lavfi -i testsrc=d=1 -c:v libopenh264 -f null -
  ```
- Check disk space in `/opt/atomiser/uploads`.
- Look for `transcode failed` in the journal; the line includes the error.
- Ensure the `atomiser` user has write permission to `/opt/atomiser/uploads` and everything in it.
- Check SELinux denials if files cannot be written.
- Check the queue. **Admin → dashboard** shows how many jobs are queued and lists
  failed transcodes with the ffmpeg error and a retry button. From the shell:
  ```bash
  sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
      "SELECT id, video_id, status, attempts, last_error FROM transcode_jobs ORDER BY id DESC LIMIT 20;"
  ```
- Jobs that stay `queued` with `attempts = 0`, while no other job is `running`,
  mean no worker is running. Check `RUN_TRANSCODE_WORKER`, and `atomiser-worker`
  if you use it. A worker logs `transcoding` when it picks up a job.

### A video is stuck on "Processing"

Jobs survive a restart, so this is almost always a real ffmpeg failure rather
than a lost task. Check the failed-transcode list on the admin dashboard for the
error, then retry it from there. A job left `running` by a crash is requeued by
any running worker once its lease has expired, a few minutes at most with the
default settings.

### Password reset emails are not arriving

Resets are queued and delivered by the email worker, not sent during the
request, so check the queue rather than assuming SMTP is broken:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
    "SELECT id, to_address, status, attempts, last_error FROM email_queue WHERE kind = 'password_reset' ORDER BY id DESC LIMIT 10;"
```

- Rows stuck at `queued` with `attempts = 0` mean no worker is running. Check
  `RUN_EMAIL_WORKER`, and `atomiser-worker` if you use it.
- Rows at `queued` with rising `attempts` mean sending fails; `last_error`
  carries the reason. `refusing to send SMTP credentials over an unencrypted
  connection` and `the server does not offer STARTTLS` are about `SMTP_STARTTLS`
  and `SMTP_SSL`: see [Email](#email-optional).
- No row at all means the request was refused before a token was minted — most
  often `SITE_URL` unset, which is logged as an error and shown on the admin
  dashboard — or that no account has that address.

### Notification emails are not arriving

- Check the admin dashboard first: it shows whether SMTP is detected, how many
  messages are queued, and any undeliverable ones with the SMTP error.
- A **`SITE_URL` is not set** banner there means notifications are being skipped
  entirely. Set it in the environment file and restart.
- Confirm the recipient is actually subscribed. An unsubscribe is per-user:
  ```bash
  sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
      "SELECT email, notify_new_videos FROM users;"
  ```
- Messages stuck at `queued` with rising `attempts` mean sending fails;
  `last_error` carries the reason. Messages that never leave
  `queued` with `attempts = 0` mean the email worker is not running; check
  `RUN_EMAIL_WORKER`.
- Remember the uploader is deliberately never notified about their own video.

### A user is locked out

Repeated failed sign-ins lock an account for `LOCKOUT_MINUTES`. The lock expires
on its own; to clear it immediately, have the user complete a password reset
(which clears it), or clear it directly. The failed attempts have to go too,
because they are what the lock is based on:

```bash
sudo -u atomiser sqlite3 /opt/atomiser/data/atomiser.db \
    "UPDATE users SET locked_until = NULL WHERE email = 'someone@example.com';
     DELETE FROM login_attempts WHERE key_kind = 'email' AND key_value = 'someone@example.com';"
```

Write the address in lower case. **Admin → audit log**, filtered to
`login_failed` and `login_throttled`, shows what triggered it and from which
addresses.

### Theme or static assets don't change after a deploy

Static files are part of the binary, and every link to one carries a `?v=` value computed from its content, so a new release changes the URLs and browsers fetch the new files at once. If you still see the old theme:

- Look for a leftover `alias` in the static location. It serves files from disk that no longer belong to the running version:
  ```bash
  sudo nginx -T | grep -A3 'location /static/'
  ```
- Confirm the new binary is the one running: `sudo systemctl restart atomiser`, then compare `sha256sum /opt/atomiser/bin/atomiser` with your build.
- Hard-reload once (`Ctrl+Shift+R`) to rule out a cached page.

### Large upload fails with `net::ERR_CONNECTION_RESET`

If a multi-hundred-MB upload resets partway through, the most common cause is a body-size limit being enforced **while the body is still streaming** — the server closes the connection before the browser finishes sending, so it reports a reset instead of a readable error. Check, in order:

1. **Cloudflare** (if the domain is orange-clouded): Cloudflare caps a single request at 100 MB on Free/Pro. Large uploads use chunked upload (50 MB chunks), so this is handled — *but only if JavaScript runs*. If the browser is doing a single POST to `/upload`, check its console for a blocked or failed `upload.js`.
2. **nginx `client_max_body_size`**: a leftover `client_max_body_size` inside `location /upload` overrides the server-level value (location beats server). Check `nginx -T | grep -B1 client_max_body_size` and remove any duplicate so the chunk endpoints inherit the server-level limit.
3. **The chunk endpoint rate limit**: if `location /upload/` was collapsed back into `location /upload` with `limit_req zone=upload`, chunks get throttled to 10 r/m and stall. Keep the two locations separate.
4. **Crash / OOM**: `journalctl -u atomiser` — if the process died mid-upload (`upstream prematurely closed connection` in the nginx error log), the box may be out of memory while transcoding, especially if other services (e.g. Synapse) share the host.

The nginx error log pinpoints which: `sudo tail -n 40 /var/log/nginx/error.log`.

---

## 15. Optional: running behind a CDN or another reverse proxy

If nginx sits behind Cloudflare, a load balancer or another proxy, every connection it sees comes from that proxy. nginx then passes the proxy's address to the app as `X-Real-IP`, so all visitors share a few addresses: the audit log is useless, and one person's failed sign-ins can throttle everybody.

Tell nginx which addresses belong to the proxy and which header holds the real client. Its own rate limits are then per visitor again as well. For Cloudflare, add this to the HTTPS `server` block:

```nginx
# One line per range listed at https://www.cloudflare.com/ips/
set_real_ip_from 173.245.48.0/20;
set_real_ip_from 103.21.244.0/22;
# ...
real_ip_header CF-Connecting-IP;
```

For another proxy, name its address and use `real_ip_header X-Forwarded-For;`. List only addresses you trust: anyone connecting from one of them can claim to be any client. Do not change the `proxy_set_header X-Real-IP $remote_addr;` line; it picks up the corrected address.

If the proxy in front terminates TLS and speaks plain HTTP to nginx, set `SITE_URL`. Otherwise the invite links shown on screen start with `http://`, because that is all nginx can tell the app.

---

For day-to-day operation and feature development, see [`README.md`](https://github.com/OMG-Software/Atomiser#readme).
