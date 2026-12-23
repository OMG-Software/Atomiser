// Package migrations embeds the ordered SQL migration scripts.
//
// Scripts run in lexical order on every startup, so each one must be
// idempotent. Column additions, which SQLite cannot express idempotently in
// DDL, live in internal/db instead.
package migrations

import "embed"

// FS holds every migration script.
//
//go:embed *.sql
var FS embed.FS
