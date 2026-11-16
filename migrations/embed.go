// Package migrations embeds the SQL schema files into the server binary,
// so the binary can set up its own database with no files alongside it.
package migrations

import "embed"

// FS holds every .sql file in this directory.
//
//go:embed *.sql
var FS embed.FS
