package migrations

import "embed"

// FS embeds SQL migration files for cmd/server and cmd/gen.
//
//go:embed *.sql
var FS embed.FS
