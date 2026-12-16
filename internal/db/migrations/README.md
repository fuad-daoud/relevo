# Migrations

One file per schema version, applied in name order, once each, in one
transaction (`applyOneMigration`, `internal/db/migrate.go`). The file that
created a table is its history: existing files are never edited, only
added to.

New migrations cite this file for the compatibility rules instead of
copying them into their header. Migrations 001-013 carry an older, fuller
list in their headers; that text is applied history and stays as it is.

## House rules

- One version per file, `NNN_name.sql`; a fresh database applies the whole
  series in order, so every statement must run on the schema its
  predecessors left.
- Add-only where possible (`ALTER TABLE ... ADD COLUMN`); a table rebuild
  is the last resort and must copy its data in the same transaction.
- Nothing inside a file guards its version: the runner applies each file
  once and records it.

## The rules the engine runs under

The schema runs on `modernc.org/sqlite`, SQLite in Go, behind `internal/db`.
What binds a migration:

- `VACUUM` cannot run inside a migration: each file runs in a transaction, and
  SQLite refuses one there. `VACUUM INTO` is refused there too, and its target
  must not exist yet.
- `PRAGMA foreign_keys` does nothing inside a transaction, and every
  connection has it on, so a table rebuild keeps its children's references
  valid at every statement.
- Driver errors are mapped in one place: `mapBusy` and `mapMasterMindKey`
  in `internal/db`. The driver reports extended result codes, so a comparison
  with a primary one masks the low byte.
- The daemon is the only process that opens the file.
- Text that is not valid UTF-8 is repaired to U+FFFD on the way in: SQLite
  would store the bytes as they came, and a value that is later encoded as JSON
  would then differ from the stored one.
- The engine still materialises one value (up to SQLite's 1 GB per-value limit)
  before relevo can see it; relevo cannot bound that transient without an engine
  limit. It bounds what it copies instead: an ad-hoc read (`relevo db query`) is
  refused when a single value exceeds 64 MiB.
- Triggers, FTS, virtual tables and generated columns are avoided by choice, not
  because the engine lacks them. A trigger fires for every connection and every
  writer, so a migration that adds one changes what every later write costs
  whether or not that writer knows; no database holds one, and
  `TestFreshSchemaHasNoCloudSyncObjects` fails on the first.
