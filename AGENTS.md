# Agent Guide for Atomiser

This document helps coding assistants (Claude, Copilot, etc.) work effectively on the Atomiser codebase.

## Project overview

Atomiser is a small, invite-only community video-hosting web application. The default site title is **Atomiser Site**. It is a single Go binary, uses server-side sessions, stores data in SQLite, and transcodes uploaded videos into multiple H.264 MP4 renditions.

All video content is authenticated: only logged-in users can upload, view, or browse videos. The app authorises each request for a video, then nginx streams the file via `X-Accel-Redirect` from an internal location, so the filesystem is never exposed directly.

It was ported from Python (FastAPI). Sites that ran the Python version upgrade in place, so their databases and uploads are a compatibility contract; see [Database](#database).

## Tech stack

| Layer | Choice |
|---|---|
| Web framework | Standard library: `net/http` with `ServeMux` patterns, `html/template` |
| Server | One static binary (`CGO_ENABLED=0`). Listens on `HOST:PORT`, or on `LISTEN_SOCKET` behind nginx |
| Reverse proxy | nginx (TLS, rate limiting, X-Accel-Redirect) |
| Database | SQLite via `modernc.org/sqlite` (pure Go) and `database/sql` |
| Migrations | Hand-written SQL files in `db/migrations/`, embedded, plus `addedColumns` in `internal/db` |
| Password hashing | Argon2id (`golang.org/x/crypto/argon2`) |
| 2FA / passkeys | TOTP (`pquerna/otp`) and WebAuthn (`go-webauthn/webauthn`) |
| Sessions | Server-side SQLite sessions; `HttpOnly`, `Secure` (in production), `SameSite=Lax` cookie |
| CSRF | Double-submit cookie pattern |
| Video transcoding | `ffmpeg` and `ffprobe` subprocesses, encoder `libopenh264` or `libx264`, whichever works |
| Packages | `.deb` and `.rpm`, built with `nfpm` by `packaging/build.sh` |
| CSS/JS | Vanilla; no build step. Embedded in the binary |

## Project layout

```
Atomiser/
├── cmd/atomiser/main.go     # Commands: serve (default), worker, migrate, bootstrap
├── internal/
│   ├── config/              # Settings from the environment and .env
│   ├── db/                  # Open, Migrate, InTx, Querier, Stamp/Now, Time, SiteTitle
│   │   └── testdata/        # Databases as the Python releases wrote them
│   ├── security/            # Tokens, Argon2, password policy, constant-time compare
│   ├── roles/               # Role names and ranking
│   ├── web/                 # HTTP foundation: Env, handler adapters, sessions, CSRF,
│   │                        # rendering, errors, client IP, audit, static files
│   ├── auth/                # Login, registration, password reset, TOTP, passkeys
│   ├── users/               # Profile and session-management routes
│   ├── invites/             # Invite generation, revocation
│   ├── admin/               # Admin + Configurator dashboard, audit viewer
│   ├── videos/              # Upload, transcode, feed, player, streaming, file cleanup
│   ├── jobs/                # Durable transcode queue and worker pool
│   ├── mail/                # Optional SMTP delivery (inert when unconfigured)
│   ├── notify/              # Email queue and worker, new-video fan-out, unsubscribe
│   ├── ratelimit/           # Sliding-window auth throttling and account lockout
│   ├── server/              # Wires everything into one handler; upgrade tests
│   └── testutil/            # Runs the whole app against a temporary database
├── web/
│   ├── embed.go             # Embeds the two directories below
│   ├── templates/           # html/template pages; base.html is the shell
│   └── static/              # css/, js/, img/ (official brand marks), manifest.json
├── db/migrations/           # Ordered .sql files (new tables only), and embed.go
├── nginx/
│   ├── atomiser.conf        # Production nginx site config
│   ├── atomiser.service     # systemd unit
│   └── atomiser-worker.service # Optional separate worker process
├── docs/
│   ├── DEPLOYMENT.md        # Production deployment and upgrade guide
│   └── PLAN.md              # Original implementation plan of the Python version (historical)
├── packaging/
│   ├── nfpm.yaml            # Contents of the .deb and .rpm packages
│   ├── preinstall.sh        # Creates the atomiser user and group
│   ├── deb/, rpm/           # Install and removal scripts of each format, and the
│   │                        # SELinux module of the .rpm (atomiser.cil)
│   ├── build.sh             # Builds the four packages into dist/packages
│   ├── test.sh              # Installs, upgrades and removes one in a container
│   └── publish-latest.sh    # Updates the rolling release (run by CI)
├── .github/workflows/ci.yml # Tests, packages, and the rolling release
├── Makefile                 # build, test, vet, run, dist, packages, clean
├── .env.example             # Every setting, documented
├── README.md                # Quick start and feature overview
├── LICENSE                  # GNU AGPL v3.0
├── AGENTS.md                # This guide (CLAUDE.md imports it)
└── CLAUDE.md                # Agent entry point; imports AGENTS.md
```

`data/` (the database) and `uploads/` (`raw/`, `raw/.staging/`, `videos/`) are created at runtime.

## Roles and permissions

Roles are ordered by rank:

1. `member` — upload and view videos; edit own profile.
2. `admin` — manage users, generate invites, delete any content.
3. `configurator` — full access; can change site title and manage admin roles.

Register a route with `env.User(h)` to require a login, or `env.Role(roles.Admin, h)` to require a rank; `env.Handle(h)` is for public routes. Everyone who is not signed in is redirected to `/auth/login`. Inside a handler use `user.Require(role)`, `user.Has(role)` or `user.IsAdmin()`.

## Key conventions

### Database

- **Existing databases must always upgrade in place.** Any database written by any earlier release, Python or Go, has to open and work, with no manual step and no rewritten rows. `internal/db/testdata` holds databases as the first and the last Python release wrote them; `internal/db` tests that migrating them preserves every value, and `internal/server/upgrade_test.go` that the site works on them. Never edit those fixtures to make a test pass.
- Upgraded databases must also stay usable by the previous release, because rolling back means only swapping the binary. So add; never drop, rename or repurpose a table or column, and give every new column a default or make it nullable.
- `db.Migrate` runs on every start, in one transaction: first all `.sql` files in lexical order, then `addedColumns`. Everything in it must be idempotent. A failure leaves the database as it was.
- **New table?** Add a `.sql` file with `CREATE TABLE IF NOT EXISTS` to `db/migrations/`. Do not edit existing files.
- **New column?** SQLite has no `ADD COLUMN IF NOT EXISTS`, so add it to `addedColumns` in `internal/db/db.go`. In a `.sql` file it would fail on the second start.
- **Timestamps go through `db.Stamp`/`db.Now` to write and `db.Time` to read, nothing else.** They are stored as text and several queries compare them as text, so every row must use the one format, which is the one Python wrote. Old rows also contain SQLite's `CURRENT_TIMESTAMP` format; `db.Time` reads both. Never scan a timestamp column into a `string` or a bare `time.Time`, and never pass a `time.Time` as a query argument.
- Many columns are NULL in older rows (`display_name`, `description`, `duration_seconds`, `thumbnail_path`, `raw_path`, `raw_size_bytes`, rendition sizes and heights). Scan them into `sql.Null*` or use `COALESCE`.
- Related writes belong in one `db.InTx`. Transactions are `BEGIN IMMEDIATE`: they take the write lock at the start, so a read-then-write transaction waits instead of failing with `SQLITE_BUSY` halfway.
- **Inside `InTx`, use only the `tx`, never `env.DB`.** `env.DB` would take a second connection, which waits for the lock that the transaction holds, until the busy timeout. The same goes for helpers: pass the `tx` on as a `db.Querier`. Do not do slow work (Argon2, SMTP, ffmpeg, file copies) inside a transaction either: it blocks every other writer.
- Close rows and check `rows.Err()` before the next statement.
- Foreign keys, WAL mode and the busy timeout are set for every connection in `db.Open`. Always open through it.
- Store token hashes with `security.HashToken`; never store a raw token. `users.notify_token` is the one exception: every email repeats it, and it grants nothing but a change of that preference.

### Routes, handlers and templates

- Each feature package has a `Service` with `New(...)` and `Register(mux)`. `internal/server` wires them together. Feature packages share code through `internal/web`, not by reaching into each other.
- Handlers return an `error`. `web.NotFound`, `web.Forbidden`, `web.BadRequest` and `web.Error` carry a message that is shown to the user; any other error is logged and shown as a generic 500. A handler must not have written a response when it returns an error.
- Render with `env.Render(w, r, status, "dir/page.html", web.Data{...})`. It supplies `User`, `SiteTitle`, `CSRF`, `Query` and `Error`. A template that uses a key the handler did not supply is an error, so a typo fails the test instead of rendering blank: pass every key the page uses.
- Pages define the blocks `title`, `content` and optionally `scripts`; `base.html` does the rest. Output is buffered, so a template error never sends half a page.
- `html/template` escapes by context. Never turn user data into `template.HTML`, `template.URL` or `template.CSS`.
- Link static files with `{{asset "css/atomiser.css"}}`. That adds a hash of the content, which is what makes the `immutable` caching safe. A name that does not exist is an error.
- Redirect with `web.Redirect`, and pass any user-supplied destination through `web.SafeNext`.

### Authentication and security

- Session cookie name is `session`. CSRF cookie name is `csrf`.
- **Only `purpose = 'session'` rows authenticate a request.** The `sessions` table also holds pending passkey challenges (`purpose = 'webauthn'`), whose token is handed to anyone who submits an email address. Accepting one as a login is an authentication bypass. Every query that looks up, lists or counts logins must filter on `purpose`.
- **CSRF on every state-changing request.** `env.ParseForm` limits the body and verifies the token; call it first, before looking anything up. JSON handlers use `readJSON` in `internal/auth`, uploads `readForm` in `internal/videos`. A missing or wrong token is always 403. State changes are never GETs, apart from `/auth/logout`.
- Cookies are `Secure` only when `ENV=production`; in local development they are not marked Secure.
- Argon2 parameters are constants in `internal/security`. Stored hashes carry their own, so changing the constants does not invalidate old passwords. Hashing is limited to a few at a time, because each one takes 64 MiB.
- When an account does not exist, call `security.BurnPasswordCheck`, so that the response takes as long as for one that does. More generally, no response may reveal whether an address is registered, by content, status or timing. Passkey sign-in answers with a decoy credential for the same reason.
- Compare secrets with `security.Equal`.
- A TOTP code is accepted once per user, and each passkey challenge can be answered once: `takeChallenge` deletes it in the statement that reads it.
- `web.ClientIP` believes `X-Real-IP` and `X-Forwarded-For` only when the connection comes from a unix socket or loopback, and prefers `X-Real-IP`, because nginx overwrites it while a client can prepend to `X-Forwarded-For`. Never read those headers directly: rate limiting depends on this.
- The request log has the path but not the query string, which can hold invite, reset and unsubscribe tokens. Do not log those tokens anywhere.
- **No inline scripts or event handlers.** The CSP is `script-src 'self'` with no `'unsafe-inline'`, so `onsubmit="return confirm(...)"` silently does nothing — the form just submits. Use `data-confirm="…"` on the form; `web/static/js/confirm.js` handles it globally.

### Video handling

- Accepted types: MP4, WebM, QuickTime and Matroska, recognised from the file's first bytes (`sniff`), never from the name or the declared type.
- Uploads are received in `uploads/raw/.staging/`, then moved to `uploads/raw/<uuid>.<ext>`. Abandoned ones are swept from staging.
- Uploads are read as a stream, so form fields have to come before the file; the CSRF token is checked before any file content is accepted.
- Transcoding produces 720p, 480p, and 360p H.264 MP4s, never larger than the source, with a midpoint thumbnail, in `uploads/videos/<video_uuid>/`. `renditions` and `formats` in `internal/videos/ffmpeg.go` hold the settings.
- **An uploaded file is hostile input to ffmpeg.** `inputArgs` names the demuxer and limits protocols to `file`, so that a crafted file cannot be read as a playlist or reach the network. Every ffmpeg and ffprobe call on an upload must use it.
- `h264Encoder` picks the encoder by **trying** each one. Do not decide by the list that ffmpeg prints: Fedora and RHEL 10 can have a stub that is listed but always fails. The two take different options, so an option added to `transcodeTo` must work with both.
- Streaming is done via `/videos/<uuid>` (HTML player) and `/stream/<uuid>/<filename>` (the actual file). In production `serveFile` sets `X-Accel-Redirect` and nginx handles byte ranges; in development the app serves the file itself.
- **Never emit several same-type `<source>` elements.** A browser plays the first source it *supports*, so three `video/mp4` sources always meant only 720p was ever served. The player ships one `src` plus a quality selector in `web/static/js/player.js`.
- `videos.Service.Delete` removes the original, every rendition, the thumbnail and the per-video directory, then the row. Use it for anything that deletes a video; deleting only the DB row leaks the media forever. Deleting a user cascades to video rows, so their videos have to be deleted this way first.
- Stored paths are checked to lie inside the upload directory, with symlinks resolved, before a file is served or deleted. Use `locate` and `removeUpload`.
- `videos.Service.PurgeOriginal` deletes the original upload once **every** rendition has succeeded, unless `KEEP_RAW_UPLOADS=true`, and sets `videos.raw_path` to NULL so storage totals stay accurate. If one failed, the original is the only copy of that quality, so it stays and the admin list offers a retry.

### Background jobs

- Uploads insert a row into `transcode_jobs` in the same transaction as the video. The worker pool, `jobs.Pool`, picks it up. It runs inside `serve` unless `RUN_TRANSCODE_WORKER=false`, or in a separate `atomiser worker`. Never transcode in a request or a bare goroutine: a restart would lose the work.
- `requeueStranded` runs at startup and then once per lease period: it resets jobs left `running` whose lease has expired, and queues any video stuck in a pending status with no job row.
- A job is claimed with a conditional `UPDATE ... WHERE status = 'queued' ... RETURNING`; that single statement is the concurrency gate. Do not replace it with a SELECT followed by an UPDATE.
- Claiming also takes a **lease** (`worker_id`, `lease_expires_at`), renewed by a heartbeat while ffmpeg runs. The heartbeat must **retry** on error, never exit: ffmpeg keeps running regardless, so giving up after one transient failure lets the lease lapse under a live job and reopens the double-transcode. Only a confirmed loss of ownership stops the work. Writes that settle a job (`settle`) are scoped by `worker_id`, so a worker that lost its lease cannot overwrite the new owner.
- Recovery reclaims only rows whose lease has expired. Never reset every `running`/`sending` row unconditionally: during a rolling restart, or with a separate worker unit alongside the web app, the starting process would requeue work another process is still doing — two ffmpeg runs writing the same rendition paths, or a notification batch delivered twice.
- `email_queue` uses the same scheme: `claim`, `keepLease`, `record` and `housekeeping` in `internal/notify/worker.go`.
- **The lease protects the job row, not the files.** A suspended worker can wake up after its lease has gone, so everything a transcode changes, rows and files, goes through `Task.Commit`, which checks ownership in the same transaction. Output is written to a temporary directory of the attempt and renamed into place inside `Commit`. Never write to a final path directly.
- An attempt in which only some renditions succeed counts as failed until the last one, because the cause is often temporary, such as a full disk. The last one publishes what there is.
- Failures retry up to `TRANSCODE_MAX_ATTEMPTS`, then mark the video `failed`. (A repair marks only its renditions, see below.) Work cut short by a shutdown goes back to the queue without counting as an attempt.
- **Retrying a video that can be played is a repair, and must never take it offline.** `jobs.Retry` turns its failed renditions into `pending` ones and leaves the video `ready`; that combination is how `Pool.run` recognises a repair (`Task.Repair`). It makes only those renditions, does not touch the other files, and leaves the video `ready` however it ends. Members are not notified again. Any other retry starts from nothing.
- Outcomes are recorded with `context.WithoutCancel`, so that a shutdown cannot lose them. On SIGTERM `serve` drains HTTP requests first and stops the workers after that.
- Video status flows `uploading` → `processing` → `ready`/`failed`. The player polls `/videos/<uuid>/status` while it is not ready.

### Email and rate limiting

- Email is optional by design. `Mailer.Enabled()` is false unless both `SMTP_HOST` and `SMTP_FROM` are set, and every feature that uses mail must still work without it. `Mailer.Send` returns false on failure; it never stops the flow that called it.
- Outbound mail is **queued, never sent inside a request**. `notify.Service.Enqueue` is the entry point, and it takes a transaction. Waiting for an SMTP round trip in a handler makes response time depend on whether the account exists, which is an enumeration oracle no amount of identical response bodies can hide — that is why `/auth/forgot` queues. The invite form (`Mailer.SendInvite`) is the deliberate exception: it is admin-only, the address is already known to the sender, and immediate success/failure feedback is worth more there.
- `Mailer.SendBatch` must track **accepted** messages explicitly rather than inferring success from the absence of an error. Ending an SMTP session can fail on its own, when the server answers QUIT with something unexpected, and treating that as a whole-batch failure requeues messages the server already took, delivering them twice.
- Never weaken transport security quietly. With `SMTP_STARTTLS=true`, a server that does not offer STARTTLS is an error, not a reason to continue in clear text: anyone on the path could strip the offer and read reset links. Credentials are refused over an unencrypted connection unless the server is on loopback. Unauthenticated plaintext relays remain allowed.
- Only `kind = 'new_video'` carries `List-Unsubscribe`. Transactional mail must not offer to unsubscribe.
- **Anything going into an email must use `Mailer.Link(path)`**, which is built from `SITE_URL` alone and fails if it is unset. Check `Mailer.LinksAvailable()` first and degrade rather than send. `Mailer.DisplayURL(r, path)` may fall back to the request host, but only because its result is rendered straight back to the person who made the request — never put it in a message. The client controls the `Host` header, and the shipped nginx config forwards it verbatim; a reset link built that way is a host-header injection that hands an attacker a live token.
- `ratelimit` counts failures against the **submitted** email string, not a resolved user id, so an unknown address is throttled exactly like a real one. Keep it that way — the difference would be an account-enumeration oracle.
- Every read and write of an email key in `ratelimit` goes through `NormalizeEmail`. Recording under the normalized address while counting under the raw one silently reopens that oracle: the real account still locks (via `ApplyLockout`, which normalizes), the unknown one never reaches the threshold, and the same mixed-case input answers 429 for one and 401 for the other.
- `Limiter.Begin` checks and counts an attempt in one transaction, before its outcome is known; `Release` or `Unlock` undoes that for a legitimate one. Checking first and counting afterwards would let a burst of parallel guesses all pass the check.
- A request that must not reveal whether an account exists does its writes in `Limiter.BeginWith`, in the same transaction that counts the attempt. A commit waits for the disk, so one more for real accounts shows in the response time. `TestCommitsDoNotRevealAccounts` counts them.
- Call `Begin` *before* the Argon2 verification, which is deliberately expensive.

### Email notifications

- New-video emails fan out through the `email_queue` table drained by `notify.Service.Run`, never sent inline. A hundred members would otherwise be a hundred blocking SMTP round trips inside the transcode worker.
- `QueueNewVideo` is idempotent: the conditional `UPDATE ... WHERE notified_at IS NULL` is the gate. The claim, the unsubscribe tokens and every queue insert must land in **one transaction** — committing the claim first means a crash in between leaves `notified_at` set with no messages queued, and because every retry then returns early those notifications are lost for good. Call it freely — a retried transcode or a second visibility flip cannot email everyone twice.
- Notifications need `SITE_URL`. The worker has no request, so there is no `Host` header to fall back on; without it the function refuses rather than sending broken links, and the admin dashboard warns.
- Members are subscribed by default (`notify_new_videos` defaults to 1). Every notification must carry an unsubscribe link, and `SendBatch` sets the RFC 8058 `List-Unsubscribe` headers for messages with an `UnsubscribeURL`.
- **The unsubscribe POST is the one state-changing route with no CSRF token.** It authenticates with the secret token from the emailed link so it works from a mail client, and there is no ambient authority to abuse. Do not "fix" it by adding a CSRF check — that breaks one-click unsubscribe.
- The unsubscribe **GET must never change anything.** Mail scanners and link prefetchers follow URLs in email, so a mutating GET silently unsubscribes people who never clicked. The GET renders a confirmation; the POST acts.

### Theme and brand

- The theme follows the OMG Software brand: **Switch orange `#FF761F`** and **charcoal `#151515`**, in flat colour, with orange or white marks on dark backgrounds.
- **Text on orange is always charcoal.** White on orange has a contrast of only 2.7:1.
- Colours are custom properties at the top of `web/static/css/atomiser.css`. Use those rather than new literal colours, and never signal danger or success by colour alone.
- The logo files in `web/static/img/` are official artwork: do not redraw, recolour, crop or restyle them. Use the standalone knob (`compact.svg`) at small sizes and the full toggle where there is room, and leave clear space of about one border width around it.

## Environment and running locally

1. Install Go (the version in `go.mod` or newer) and ffmpeg with the `libopenh264` or `libx264` encoder. On Fedora these are the packages `golang`, `ffmpeg-free` and `openh264`; on Debian and Ubuntu `ffmpeg` has the second one.
2. Copy `.env.example` to `.env`. The defaults work.
3. Bootstrap the first Configurator, which prints a one-time password:
   ```bash
   go run ./cmd/atomiser bootstrap --email you@example.com --name "Your Name"
   ```
4. Run:
   ```bash
   make run
   ```

Templates and static files are compiled in, so restart to see a change to them.

### Tests

- Run `gofmt -l .`, `make vet` and `make test` (which uses the race detector) before committing. CI does the same.
- Tests that go through HTTP use `internal/testutil`: `testutil.New(t)` starts the whole app on a temporary database, `h.LoginAs(user)` returns a client that handles cookies and CSRF.
- Tests that really transcode skip themselves if ffmpeg has no working H.264 encoder. CI runs them with `libx264` on Ubuntu and with `libopenh264` in a Fedora container. Check for skips before you conclude that a transcoding change works.
- Do not wait with a fixed sleep in a test; poll for the condition.

## Common gotchas

- **Git repository.** Tracked with git and hosted publicly at
  <https://github.com/OMG-Software/Atomiser> (`origin`, default branch `main`).
- **Never commit secrets or runtime data.** `.gitignore` excludes `.env`, `data/`
  (real user accounts, Argon2 hashes, TOTP secrets), `uploads/`, build output and
  debug cookie files. The repo is public — check `git status` before
  committing and never use `git add -f` on those paths.
- **File paths.** Use `Config.UploadDir`, `RawDir()`, `StagingDir()`, `VideosDir()` and `DatabasePath`; never hard-code filesystem paths. Relative settings are resolved against the working directory at startup.
- **Role comparisons.** Always compare roles via `roles.Has` or the `User` methods, which rank them; do not compare role strings to decide on access.
- **Two processes may share the database.** `serve` and `atomiser worker` can run side by side, and a restart overlaps old and new. State kept in memory is only safe for things that may differ between processes or be lost.
- **`go build` without `CGO_ENABLED=0`** can produce a binary that depends on the build machine's libc. Use `make build` or `make dist`.
- **`.env` is parsed by `internal/config/dotenv.go`**, which follows python-dotenv, because existing sites have files written for it. Do not swap in a Go package: the usual one expands `$NAME`, which corrupts passwords containing a `$`.
- **New setting?** Add it to `Config` and `FromLookup` in `internal/config`, and to `.env.example`.

## How to extend

- New routes: add them to the feature package they belong to, or create a package with a `Service` and `Register`, and wire it up in `internal/server/server.go`.
- New pages: add a template under `web/templates/` that defines `title` and `content`. It is picked up automatically.
- New static assets: place in `web/static/` and reference with `{{asset "..."}}`.
- New DB tables and columns: see [Database](#database).

## Deployment notes

Production uses nginx as a reverse proxy to the app's unix socket (`LISTEN_SOCKET`). `docs/DEPLOYMENT.md` is the full guide, including the upgrade from the Python version; keep it, `.env.example` and the files in `nginx/` in step with the code.

- Static files are served by the app, and nginx proxies `/static/`. Do not point nginx at a directory for them: on an upgraded server it would serve the old theme from leftover files.
- Video and thumbnail files are served through the internal `/internal/` location after the app returns `X-Accel-Redirect`. Never expose `/internal/` directly to the internet.
- The systemd units confine ffmpeg as well as the app. If a change makes either need more access, change the unit deliberately and explain it there.
- **Rolling release.** A push to `main` that passes every CI job moves the tag `latest` and replaces the packages of that release; the tag is not a version, so never build on it staying put. The packages use the same paths and units as the manual install in `docs/DEPLOYMENT.md`. Keep it that way, because a package can be installed over one.
- Package scripts must never delete or replace the database, the uploads or `/etc/atomiser/atomiser.env`, and must leave a service alone that the administrator has disabled. `packaging/test.sh` checks this; run it for a `.deb` and an `.rpm` after changing anything in `packaging/` or the units. It checks the SELinux module only against the policy files; containers cannot enforce it. After a change to the module, the socket or the paths, try it on a system in enforcing mode, with nginx in front.
- The service must not need anything on the server except ffmpeg and its two data directories.
