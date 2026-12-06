// Package migrations embeds the SQL migration files so the migrate command
// and the integration tests ship with the exact schema they were built against.
package migrations

import "embed"

// FS holds NNNN_name.up.sql and NNNN_name.down.sql files.
//
//go:embed *.sql
var FS embed.FS
