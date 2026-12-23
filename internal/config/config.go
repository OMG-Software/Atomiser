// Package config loads application settings from the environment and .env.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds every runtime setting. Names mirror the environment variables
// documented in .env.example.
type Config struct {
	Env        string
	Production bool
	// SecretKey keys values that must be unguessable yet stable across restarts.
	// Empty when unset or left at the example placeholder.
	SecretKey    string
	DatabasePath string // absolute
	UploadDir    string // absolute
	MaxUploadMB  int64
	Host         string
	Port         int
	// ListenSocket, when set, is a unix socket path served instead of Host:Port.
	ListenSocket string
	// SiteURL has no trailing slash. Every emailed link is built from it.
	SiteURL        string
	WebAuthnRPID   string
	TranscodeVideo bool

	TranscodeConcurrency int
	TranscodeMaxAttempts int
	TranscodeLease       time.Duration
	KeepRawUploads       bool
	RunTranscodeWorker   bool

	RateLimitEnabled         bool
	RateLimitWindow          time.Duration
	LoginMaxFailuresPerEmail int
	LoginMaxFailuresPerIP    int
	LockoutMinutes           int

	SMTPHost         string
	SMTPPort         int
	SMTPUsername     string
	SMTPPassword     string
	SMTPFrom         string
	SMTPStartTLS     bool
	SMTPSSL          bool
	SMTPTimeout      time.Duration
	PasswordResetTTL time.Duration

	NotifyNewVideos    bool
	RunEmailWorker     bool
	EmailBatchSize     int
	EmailPoll          time.Duration
	EmailMaxAttempts   int
	EmailRetryMinutes  int
	EmailRetentionDays int
	EmailLease         time.Duration
}

// Load reads .env (if present, without overriding real environment variables)
// and returns the resulting configuration.
func Load() (*Config, error) {
	text, err := os.ReadFile(".env")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading .env: %w", err)
	}
	vars, skipped := parseDotenv(string(text), os.LookupEnv)
	for _, line := range skipped {
		slog.Warn("ignoring a line in .env that is not NAME=value", "line", line) // the text may be a secret
	}
	return FromLookup(func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok {
			return v, true
		}
		v, ok := vars[key]
		return v, ok
	})
}

// FromLookup builds a Config from an arbitrary variable source.
func FromLookup(lookup func(string) (string, bool)) (*Config, error) {
	e := env{lookup: lookup}
	c := &Config{
		Env:            e.str("ENV", "development"),
		MaxUploadMB:    int64(e.atLeast("MAX_UPLOAD_MB", 500, 1)),
		Host:           e.str("HOST", "127.0.0.1"),
		Port:           e.atLeast("PORT", 8000, 0),
		ListenSocket:   e.str("LISTEN_SOCKET", ""),
		SiteURL:        strings.TrimRight(e.str("SITE_URL", ""), "/"),
		WebAuthnRPID:   e.str("WEBAUTHN_RP_ID", "localhost"),
		TranscodeVideo: e.boolean("TRANSCODE_VIDEOS", true),

		TranscodeConcurrency: e.atLeast("TRANSCODE_CONCURRENCY", 1, 1),
		TranscodeMaxAttempts: e.atLeast("TRANSCODE_MAX_ATTEMPTS", 3, 1),
		TranscodeLease:       time.Duration(e.atLeast("TRANSCODE_LEASE_SECONDS", 120, 30)) * time.Second,
		KeepRawUploads:       e.boolean("KEEP_RAW_UPLOADS", false),
		RunTranscodeWorker:   e.boolean("RUN_TRANSCODE_WORKER", true),

		RateLimitEnabled:         e.boolean("RATE_LIMIT_ENABLED", true),
		RateLimitWindow:          time.Duration(e.atLeast("RATE_LIMIT_WINDOW_SECONDS", 900, 1)) * time.Second,
		LoginMaxFailuresPerEmail: e.atLeast("LOGIN_MAX_FAILURES_PER_EMAIL", 8, 1),
		LoginMaxFailuresPerIP:    e.atLeast("LOGIN_MAX_FAILURES_PER_IP", 25, 1),
		LockoutMinutes:           e.atLeast("LOCKOUT_MINUTES", 15, 1),

		SMTPHost:         e.str("SMTP_HOST", ""),
		SMTPPort:         e.atLeast("SMTP_PORT", 587, 1),
		SMTPUsername:     e.str("SMTP_USERNAME", ""),
		SMTPPassword:     e.str("SMTP_PASSWORD", ""),
		SMTPFrom:         e.str("SMTP_FROM", ""),
		SMTPStartTLS:     e.boolean("SMTP_STARTTLS", true),
		SMTPSSL:          e.boolean("SMTP_SSL", false),
		SMTPTimeout:      time.Duration(e.atLeast("SMTP_TIMEOUT", 20, 1)) * time.Second,
		PasswordResetTTL: time.Duration(e.atLeast("PASSWORD_RESET_TTL_MINUTES", 60, 1)) * time.Minute,

		NotifyNewVideos:    e.boolean("NOTIFY_NEW_VIDEOS", true),
		RunEmailWorker:     e.boolean("RUN_EMAIL_WORKER", true),
		EmailBatchSize:     e.atLeast("EMAIL_BATCH_SIZE", 20, 1),
		EmailPoll:          time.Duration(e.atLeast("EMAIL_POLL_SECONDS", 10, 1)) * time.Second,
		EmailMaxAttempts:   e.atLeast("EMAIL_MAX_ATTEMPTS", 3, 1),
		EmailRetryMinutes:  e.atLeast("EMAIL_RETRY_MINUTES", 5, 1),
		EmailRetentionDays: e.atLeast("EMAIL_RETENTION_DAYS", 30, 1),
		EmailLease:         time.Duration(e.atLeast("EMAIL_LEASE_SECONDS", 300, 30)) * time.Second,
	}
	c.Production = c.Env == "production"
	if key := e.str("SECRET_KEY", ""); key != "change-me-in-production" {
		c.SecretKey = key
	}
	c.DatabasePath = e.path("DATABASE_PATH", "./data/atomiser.db")
	c.UploadDir = e.path("UPLOAD_DIR", "./uploads")
	return c, e.err
}

// MailEnabled reports whether enough SMTP settings exist to attempt delivery.
func (c *Config) MailEnabled() bool { return c.SMTPHost != "" && c.SMTPFrom != "" }

// MaxUploadBytes is the largest accepted video.
func (c *Config) MaxUploadBytes() int64 { return c.MaxUploadMB << 20 }

// RawDir holds original uploads.
func (c *Config) RawDir() string { return filepath.Join(c.UploadDir, "raw") }

// StagingDir holds partially received uploads.
func (c *Config) StagingDir() string { return filepath.Join(c.RawDir(), ".staging") }

// VideosDir holds one directory of renditions per video.
func (c *Config) VideosDir() string { return filepath.Join(c.UploadDir, "videos") }

// EnsureDirs creates the runtime directories.
func (c *Config) EnsureDirs() error {
	for _, dir := range []string{filepath.Dir(c.DatabasePath), c.StagingDir(), c.VideosDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// env accumulates the first parse error so FromLookup reads as one literal.
type env struct {
	lookup func(string) (string, bool)
	err    error
}

func (e *env) str(key, def string) string {
	if v, ok := e.lookup(key); ok {
		return v
	}
	return def
}

func (e *env) boolean(key string, def bool) bool {
	v, ok := e.lookup(key)
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (e *env) atLeast(key string, def, minimum int) int {
	n := def
	if v, ok := e.lookup(key); ok {
		parsed, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			e.fail(fmt.Errorf("%s must be a whole number, got %q", key, v))
			return def
		}
		n = parsed
	}
	return max(n, minimum)
}

func (e *env) path(key, def string) string {
	abs, err := filepath.Abs(e.str(key, def))
	e.fail(err)
	return abs
}

func (e *env) fail(err error) {
	if e.err == nil {
		e.err = err
	}
}
