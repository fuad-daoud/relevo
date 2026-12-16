// Package oldschema holds the schema v0.27.3 left its two databases at, as the
// migrations that version ran, so tests can build the files the converter
// reads. No production code imports it.
package oldschema

import "embed"

// Files holds the migrations, which run in name order, and SCOPES.md, which says
// what each table holds and in which of the two files.
//
//go:embed *.sql SCOPES.md
var Files embed.FS
