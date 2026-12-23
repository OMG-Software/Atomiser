<p align="center">
  <img src="web/static/img/icon-256.png" alt="Atomiser" width="128" height="128">
</p>

# Atomiser

A small, invite-only community video-hosting web application, written in Go and deployed as a single binary.
The default page title is **Atomiser Site** and is editable in the admin settings UI.

## Features

- **Invite-only registration** — invite links with expiry, a use limit, an admin-only note, and revocation.
- **Role-based access** — Configurator, Admin, and Member roles.
- **Authentication** — email/password with Argon2id, TOTP two-factor, and WebAuthn passkeys.
- **Brute-force protection** — in-app sliding-window throttling and account lockout on the auth endpoints, independent of the nginx rate-limit zones.
- **Session management** — users see every device signed in to their account and can revoke any of them; admins can sign a user out everywhere.
- **Protected video hosting** — only authenticated users can upload or view content.
- **Large uploads** — the browser sends big files in chunks, so they fit through a CDN's request size limit.
- **Transcoding with a durable queue** — uploads are transcoded into 720p, 480p, and 360p MP4s with a poster thumbnail. Jobs live in the database, so a restart mid-transcode resumes instead of stranding the video, and failures retry.
- **Quality selection** — the player offers every rendition and remembers the viewer's choice, preserving playback position when switching.
- **Live processing feedback** — a video still transcoding shows progress and swaps in the player automatically when it is ready.
- **Secure streaming** — the app checks permission and nginx serves the file through X-Accel-Redirect, so the file system is never exposed directly.
- **Activity feed** — default landing page shows the latest site-visible videos.
- **User profiles** — each profile lists videos posted by that user; owners can edit, re-scope, or delete their own videos.
- **Admin dashboard** — storage use per user, videos by status, recent registrations, and one-click retry of failed transcodes.
- **Audit log viewer** — filter the recorded activity trail by action, user, and date range.
- **Optional email** — with SMTP configured, invites can be emailed, users can reset their own passwords, and members are notified when someone posts a new video. Without it the site uses copy-paste invite links and admin-driven resets.
- **New-video notifications** — members are emailed when a video goes live, with a one-click unsubscribe link in every message. Delivery runs through a durable queue with retries, so a mail server hiccup does not lose notifications.
- **One file to deploy** — templates, theme and database migrations are compiled in. The server needs only ffmpeg, and nginx in front.

## Upgrading from the Python version

Earlier releases were written in Python. This version uses the same database and uploads directory in place: a database from any earlier release is upgraded automatically on first start, and accounts, passwords, two-factor codes and signed-in sessions keep working. The environment file, systemd unit and nginx site need small changes. Follow [Upgrading from the Python version](docs/DEPLOYMENT.md#11-upgrading-from-the-python-version), and back up first.

## Quick start (local)

1. Install [Go](https://go.dev/dl/) (the version in `go.mod` or newer) and ffmpeg with the `libopenh264` or `libx264` encoder. Fedora: `sudo dnf install golang ffmpeg-free openh264`. Debian and Ubuntu: `sudo apt install ffmpeg`.
2. Clone the repository and create your settings:
   ```bash
   git clone https://github.com/OMG-Software/Atomiser.git
   cd Atomiser
   cp .env.example .env
   ```
   The defaults work for local use.
3. Create the first Configurator account. It prints a one-time password:
   ```bash
   go run ./cmd/atomiser bootstrap --email you@example.com --name "Your Name"
   ```
   To choose the password yourself, set `ATOMISER_BOOTSTRAP_PASSWORD` for that command.
4. Run the app:
   ```bash
   make run
   ```
5. Open http://localhost:8000/ and log in. Use `localhost` rather than `127.0.0.1` if you want to try passkeys.

## Commands

`make build` produces the `atomiser` binary, which has these commands:

| Command | Purpose |
|---|---|
| `atomiser serve` | Run the website with its transcode and email workers. The default. |
| `atomiser worker` | Run only the workers, as a separate process |
| `atomiser migrate` | Create or upgrade the database, then exit |
| `atomiser bootstrap` | Create the first Configurator |

Settings come from environment variables and from `.env` in the working directory. [`.env.example`](.env.example) describes all of them.

For development, `make test` runs the tests with the race detector, `make vet` runs `go vet`, `make dist` builds a release archive, and `make packages` builds the `.deb` and `.rpm` packages. Tests that transcode need one of the two encoders and are skipped without it. [`AGENTS.md`](AGENTS.md) describes the code and its rules.

## Roles

- **Configurator** — full access; can change site title, manage roles, and delete anything.
- **Admin** — manage users, invites, and content; cannot change global site settings or demote Configurators.
- **Member** — upload and view videos; edit own profile.

## Production deployment

The recommended stack is a Linux VPS/bare-metal server with nginx as a reverse proxy.

The rolling release [`latest`](https://github.com/OMG-Software/Atomiser/releases/tag/latest) has packages for Ubuntu, Debian, Fedora and RHEL (64-bit x86), rebuilt on every merge to `main`. They create the `atomiser` user and group and a service that runs as that user, and set up SELinux on Fedora and RHEL. See [Install a package](docs/DEPLOYMENT.md#install-a-package) for the commands and what to do afterwards.

A detailed, step-by-step guide is in [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md). The high-level steps without a package are:

1. Run `make dist` and extract the archive to `/opt/atomiser` on the server.
2. Create an unprivileged user and give it `/opt/atomiser/data` and `/opt/atomiser/uploads`.
3. Create `/etc/atomiser/atomiser.env` from `.env.example` and set `ENV=production`, `LISTEN_SOCKET`, paths, domain, etc.
4. Bootstrap the first Configurator.
5. Install `nginx/atomiser.service` and start the service.
6. Obtain TLS certificates (e.g. Let's Encrypt with certbot) and install `nginx/atomiser.conf`.

The guide also covers SELinux, Cloudflare, backups, upgrades, troubleshooting, and a security checklist.

## Optional email

Atomiser runs with no mail server by default. Set `SMTP_HOST` **and** `SMTP_FROM`
in your `.env` to additionally enable:

- **Emailed invites** — an optional "email it to" field on the invite form. The
  link is still shown on screen, so a delivery failure never loses the invite.
- **Self-service password reset** — `/auth/forgot` sends a single-use link that
  expires after `PASSWORD_RESET_TTL_MINUTES`. Completing a reset signs the
  account out of every device.
- **New-video notifications** — when a video finishes transcoding and is visible
  to the site, every subscribed member is emailed a link to it. Members are
  subscribed by default and can opt out from their profile or from the
  unsubscribe link carried by every notification (including the native
  "unsubscribe" button in mail clients that support RFC 8058). Set
  `NOTIFY_NEW_VIDEOS=false` to disable the feature for the whole site.

Set `SITE_URL` as well: every emailed link is built from it. The request's
`Host` header is not used instead, because the client controls it. Without
`SITE_URL`, password recovery is refused, invites cannot be emailed and no
notification is sent. The admin dashboard shows a warning if this is the case.

Notifications are delivered through a queue rather than sent inline, so a
fan-out to a large membership never blocks a transcode, failures retry with a
backoff, and a restart mid-send resumes. The admin dashboard reports how many
messages are queued, sent and undeliverable.

With SMTP unset, `/auth/forgot` explains that an admin performs resets, the
invite form omits the email field, the profile page hides the notification
setting, and nothing is ever queued.

## Security notes

- Cookies are `Secure` in production and use `SameSite=Lax`; the session cookie is `HttpOnly`.
- Forms include CSRF tokens using the double-submit cookie pattern, and a strict Content Security Policy forbids inline scripts.
- Uploaded files are inspected with magic-byte detection before being accepted.
- Video files are only accessible through authenticated app endpoints, or nginx internal redirects that those endpoints issue.
- Passwords are hashed with Argon2id.
- TOTP uses a server-side secret per user; passkey credentials are bound to the origin.
- Failed sign-ins are throttled per email address and per source IP, and an account locks after repeated failures. An unknown address is throttled identically to a real one, so the response cannot be used to enumerate accounts.
- Session, invite and password reset tokens are stored only as hashes. Reset tokens are single-use and expire.
- SMTP credentials are never sent over an unencrypted network connection.

## License

Copyright (C) 2026 James Chapman / OMG-Software

Licensed under the GNU Affero General Public License v3.0 — see
[`LICENSE`](LICENSE) for the full text.

Atomiser is intended to be run as a network service, so the AGPL's section 13
matters here: if you run a modified version and let other people use it over a
network, you must offer those users the source of your modified version. Plain
distribution of the source is covered by the usual GPL terms.
