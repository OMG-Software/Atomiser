-- Written by the final Python release (49cbf52) through its own routes, then dumped with
-- sqlite3 .dump. All accounts are synthetic. @UPLOADS@ stands for the upload directory.
PRAGMA foreign_keys=OFF;
BEGIN TRANSACTION;
CREATE TABLE config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    site_title TEXT NOT NULL DEFAULT 'Atomiser Site',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO config VALUES(1,'Legacy Títle','2026-12-23 13:57:42','2026-12-23T13:57:43.220429+00:00');
CREATE TABLE users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    email TEXT UNIQUE NOT NULL,
    password_hash TEXT NOT NULL,
    display_name TEXT,
    role TEXT NOT NULL CHECK (role IN ('configurator', 'admin', 'member')),
    totp_secret TEXT,
    totp_enabled INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
, is_bootstrap INTEGER NOT NULL DEFAULT 0, locked_until TIMESTAMP, notify_new_videos INTEGER NOT NULL DEFAULT 1, notify_token TEXT);
INSERT INTO users VALUES(1,'owner@example.com','$argon2id$v=19$m=65536,t=3,p=1$45xkRygrss2yWXVwKM2OgQ$nyobAT5gLZG+T2tYS6zWUUtbuvlkiuRanD/o1AhzvNM','Legacy Owner','configurator',NULL,0,'2026-12-23 13:57:43',1,NULL,1,NULL);
INSERT INTO users VALUES(2,'member@example.com','$argon2id$v=19$m=65536,t=3,p=1$5fq4oAU43cYlRJejm93Ybg$5Zc5lhr6fVtorRNVufP8noHOjRaYk6zGUm+n8YFGbm8','Legacy Member','member','JBSWY3DPEHPK3PXP',1,'2026-12-23 13:57:43',0,NULL,1,'WXRP6FElZgTWJmFAjFmX0gIXOeXLYCejr_s2iRltCqQ');
CREATE TABLE sessions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash TEXT UNIQUE NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMP NOT NULL,
    last_used_at TIMESTAMP,
    ip TEXT,
    user_agent TEXT,
    webauthn_challenge BLOB,
    webauthn_state TEXT
, purpose TEXT NOT NULL DEFAULT 'session');
INSERT INTO sessions VALUES(3,'2643f7be36cdfb283688b1a18c0b923661046fee4f997c75b8003ddec10d8c97',2,'2026-12-23 13:57:45','2999-01-01T00:00:00+00:00',NULL,'203.0.113.7','Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0',NULL,NULL,'session');
CREATE TABLE webauthn_credentials (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    credential_id BLOB UNIQUE NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    public_key BLOB NOT NULL,
    sign_count INTEGER NOT NULL DEFAULT 0,
    transports TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE invites (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash TEXT UNIQUE NOT NULL,
    created_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
    used_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
    max_uses INTEGER NOT NULL DEFAULT 1,
    used_count INTEGER NOT NULL DEFAULT 0,
    expires_at TIMESTAMP NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
, note TEXT, revoked_at TIMESTAMP);
INSERT INTO invites VALUES(1,'206d2d427ba4e6917d3baca8c4da4b346d0b0406499596514712bb823be5a543',1,2,3,1,'2999-01-01T00:00:00+00:00','2026-12-23 13:57:43',NULL,NULL);
CREATE TABLE videos (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    uuid TEXT UNIQUE NOT NULL,
    owner_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    description TEXT,
    visibility TEXT NOT NULL DEFAULT 'site' CHECK (visibility IN ('site', 'private')),
    status TEXT NOT NULL DEFAULT 'uploading' CHECK (status IN ('uploading', 'processing', 'ready', 'failed')),
    raw_path TEXT,
    thumbnail_path TEXT,
    duration_seconds INTEGER,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
, raw_size_bytes INTEGER, notified_at TIMESTAMP);
INSERT INTO videos VALUES(1,'c871d0aa-a567-49c8-9eca-d01430e1ad3d',1,'Legacy public','From the Python app','site','ready',NULL,'@UPLOADS@/videos/c871d0aa-a567-49c8-9eca-d01430e1ad3d/poster.jpg',1,'2026-12-23 13:57:43',25682,'2026-12-23T13:57:44.315534+00:00');
INSERT INTO videos VALUES(2,'c939668a-3021-4c78-b84d-aeeb70170482',1,'Legacy private','From the Python app','private','ready',NULL,'@UPLOADS@/videos/c939668a-3021-4c78-b84d-aeeb70170482/poster.jpg',1,'2026-12-23 13:57:43',25682,NULL);
INSERT INTO videos VALUES(3,'396736a5-78d4-4738-9d1f-7976efaffb4c',1,'Legacy pending','','site','uploading','@UPLOADS@/raw/396736a5-78d4-4738-9d1f-7976efaffb4c.mp4',NULL,NULL,'2026-12-23 13:57:45',25682,NULL);
CREATE TABLE video_renditions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    video_id INTEGER NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
    label TEXT NOT NULL,
    width INTEGER,
    height INTEGER,
    file_path TEXT NOT NULL,
    size_bytes INTEGER,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'ready', 'failed')),
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO video_renditions VALUES(1,1,'720p',NULL,NULL,'@UPLOADS@/videos/c871d0aa-a567-49c8-9eca-d01430e1ad3d/720p.mp4',119797,'ready','2026-12-23 13:57:43');
INSERT INTO video_renditions VALUES(2,1,'480p',NULL,NULL,'@UPLOADS@/videos/c871d0aa-a567-49c8-9eca-d01430e1ad3d/480p.mp4',71859,'ready','2026-12-23 13:57:43');
INSERT INTO video_renditions VALUES(3,1,'360p',NULL,NULL,'@UPLOADS@/videos/c871d0aa-a567-49c8-9eca-d01430e1ad3d/360p.mp4',51413,'ready','2026-12-23 13:57:43');
INSERT INTO video_renditions VALUES(4,2,'720p',NULL,NULL,'@UPLOADS@/videos/c939668a-3021-4c78-b84d-aeeb70170482/720p.mp4',119797,'ready','2026-12-23 13:57:44');
INSERT INTO video_renditions VALUES(5,2,'480p',NULL,NULL,'@UPLOADS@/videos/c939668a-3021-4c78-b84d-aeeb70170482/480p.mp4',71859,'ready','2026-12-23 13:57:44');
INSERT INTO video_renditions VALUES(6,2,'360p',NULL,NULL,'@UPLOADS@/videos/c939668a-3021-4c78-b84d-aeeb70170482/360p.mp4',51413,'ready','2026-12-23 13:57:44');
CREATE TABLE audit_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
    action TEXT NOT NULL,
    target_type TEXT,
    target_id TEXT,
    ip TEXT,
    user_agent TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO audit_log VALUES(1,1,'login',NULL,NULL,'127.0.0.1','python-httpx/0.29.0','2026-12-23 13:57:43');
INSERT INTO audit_log VALUES(2,1,'settings_changed','config','Legacy Títle','127.0.0.1','python-httpx/0.29.0','2026-12-23 13:57:43');
INSERT INTO audit_log VALUES(3,2,'registered','invite','1','127.0.0.1','python-httpx/0.29.0','2026-12-23 13:57:43');
CREATE TABLE transcode_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    video_id INTEGER NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'done', 'failed')),
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    started_at TIMESTAMP,
    finished_at TIMESTAMP
, worker_id TEXT, lease_expires_at TIMESTAMP);
INSERT INTO transcode_jobs VALUES(1,1,'done',1,NULL,'2026-12-23T13:57:43.632849+00:00','2026-12-23T13:57:43.723388+00:00','2026-12-23T13:57:44.314952+00:00','legacy-host:1:0a1b2c3d',NULL);
INSERT INTO transcode_jobs VALUES(2,2,'done',1,NULL,'2026-12-23T13:57:43.722287+00:00','2026-12-23T13:57:44.315798+00:00','2026-12-23T13:57:45.015922+00:00','legacy-host:1:0a1b2c3d',NULL);
INSERT INTO transcode_jobs VALUES(3,3,'queued',0,NULL,'2026-12-23T13:57:45.124461+00:00',NULL,NULL,NULL,NULL);
CREATE TABLE password_resets (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash TEXT UNIQUE NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TIMESTAMP NOT NULL,
    used_at TIMESTAMP,
    requested_ip TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE login_attempts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    scope TEXT NOT NULL,          -- 'login', 'register', 'passkey', 'forgot'
    key_kind TEXT NOT NULL,       -- 'ip' or 'email'
    key_value TEXT NOT NULL,
    successful INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMP NOT NULL
);
INSERT INTO login_attempts VALUES(1,'login','email','member@example.com',0,'2026-12-23T13:57:45.126170+00:00');
INSERT INTO login_attempts VALUES(2,'login','ip','203.0.113.7',0,'2026-12-23T13:57:45.126170+00:00');
CREATE TABLE email_queue (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    -- NULL once the recipient's account is deleted; the address is kept so an
    -- in-flight message can still be delivered or reported on.
    user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
    to_address TEXT NOT NULL,
    subject TEXT NOT NULL,
    body TEXT NOT NULL,
    -- 'new_video', 'test', etc. Lets the admin view group them.
    kind TEXT NOT NULL DEFAULT 'notification',
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'sending', 'sent', 'failed')),
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    -- Set into the future to back a retry off; the worker ignores rows whose
    -- scheduled_for has not arrived.
    scheduled_for TIMESTAMP NOT NULL,
    created_at TIMESTAMP NOT NULL,
    sent_at TIMESTAMP
, worker_id TEXT, lease_expires_at TIMESTAMP);
INSERT INTO email_queue VALUES(1,2,'member@example.com','New video on Legacy Títle: Legacy public',unistr('Legacy Owner posted a new video on Legacy Títle.\u000a\u000aLegacy public\u000a\u000aFrom the Python app\u000a\u000aWatch it here:\u000ahttps://videos.example.com/videos/c871d0aa-a567-49c8-9eca-d01430e1ad3d\u000a\u000a---\u000aYou are receiving this because you are a member of Legacy Títle with new-video notifications turned on.\u000aTurn them off:\u000ahttps://videos.example.com/notifications/unsubscribe?token=WXRP6FElZgTWJmFAjFmX0gIXOeXLYCejr_s2iRltCqQ\u000a'),'new_video','queued',0,NULL,'2026-12-23T13:57:44.315534+00:00','2026-12-23T13:57:44.315534+00:00',NULL,NULL,NULL);
PRAGMA writable_schema=ON;
CREATE TABLE IF NOT EXISTS sqlite_sequence(name,seq);
DELETE FROM sqlite_sequence;
INSERT INTO sqlite_sequence VALUES('users',2);
INSERT INTO sqlite_sequence VALUES('sessions',3);
INSERT INTO sqlite_sequence VALUES('audit_log',3);
INSERT INTO sqlite_sequence VALUES('invites',1);
INSERT INTO sqlite_sequence VALUES('videos',3);
INSERT INTO sqlite_sequence VALUES('transcode_jobs',3);
INSERT INTO sqlite_sequence VALUES('video_renditions',6);
INSERT INTO sqlite_sequence VALUES('email_queue',1);
INSERT INTO sqlite_sequence VALUES('login_attempts',2);
CREATE INDEX idx_users_email ON users(email);
CREATE INDEX idx_sessions_token ON sessions(token_hash);
CREATE INDEX idx_sessions_user ON sessions(user_id);
CREATE INDEX idx_webauthn_user ON webauthn_credentials(user_id);
CREATE INDEX idx_invites_token ON invites(token_hash);
CREATE INDEX idx_videos_owner ON videos(owner_id);
CREATE INDEX idx_videos_created ON videos(created_at);
CREATE INDEX idx_renditions_video ON video_renditions(video_id);
CREATE INDEX idx_audit_user ON audit_log(user_id);
CREATE INDEX idx_jobs_status ON transcode_jobs(status, id);
CREATE INDEX idx_jobs_video ON transcode_jobs(video_id);
CREATE INDEX idx_password_resets_token ON password_resets(token_hash);
CREATE INDEX idx_password_resets_user ON password_resets(user_id);
CREATE INDEX idx_login_attempts_lookup
    ON login_attempts(scope, key_kind, key_value, created_at);
CREATE INDEX idx_audit_created ON audit_log(created_at);
CREATE INDEX idx_audit_action ON audit_log(action);
CREATE INDEX idx_email_queue_pending ON email_queue(status, scheduled_for, id);
CREATE INDEX idx_email_queue_user ON email_queue(user_id);
PRAGMA writable_schema=OFF;
COMMIT;
