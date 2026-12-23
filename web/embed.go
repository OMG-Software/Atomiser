// Package webassets embeds the HTML templates and static files so the
// application deploys as a single binary.
package webassets

import "embed"

// FS holds the templates/ and static/ trees.
//
//go:embed templates static
var FS embed.FS
