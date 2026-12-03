// Package migrations embeds the plain SQL schema files. Names start with a timestamp and are
// applied in name order by internal/db.Migrate. Schemas only ever grow: add, never drop or rename.
package migrations

import "embed"

//go:embed *.sql
var Files embed.FS
