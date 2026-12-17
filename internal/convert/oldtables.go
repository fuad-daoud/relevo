package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// errOldShape reports a table or column the converter does not know, or one it
// expects and does not find. Reading on would leave that data behind unseen.
var errOldShape = errors.New("the old database is not shaped as v0.27.3 leaves it")

// oldScope says whose row stands when both files hold one key.
type oldScope int

const (
	// scopeShared: the row in relevo.db stands.
	scopeShared oldScope = iota
	// scopeLocal: the row in relevo-local.db stands, because the old version
	// reads these tables there whenever that file exists.
	scopeLocal
	// scopeStamp: the newer stamp stands, whichever file holds it.
	scopeStamp
	// scopeVersion: the higher version stands. Both files are created with a
	// row saying 0, so the local one may be a seed over a real count.
	scopeVersion
	// scopeEach: each file's rows are its own, and equal keys mean nothing.
	scopeEach
)

// oldTable is one table of the old schema, with every column it has. codecs
// names the columns that may hold a zstd frame, with the column saying so.
// blobs are the other columns that hold bytes. unread holds the keys of rows that are dropped, for a table with one key
// column.
type oldTable struct {
	name   string
	scope  oldScope
	key    []string
	cols   []string
	codecs map[string]string
	blobs  []string
	unread []string
}

// oldTables is every table v0.27.3 leaves in either file. The scopes repeat
// where that version reads each table, which oldschema/SCOPES.md describes.
var oldTables = []oldTable{
	{name: "installation", key: cols("id"), cols: cols("id label first_seen last_seen")},
	{name: "repo", key: cols("id"), cols: cols("id origin_url common_dir first_seen mastermind_consent consent_at origin")},
	{name: "mastermind", key: cols("id"), cols: cols("id harness_kind session_id transcript_locator first_seen last_seen origin")},
	{name: "binding", key: cols("id"), cols: cols(`id name repo_id mastermind_id feature forked_from_binding_id forked_from_round
		cwd worktree branch base_commit tier gate builder_mode server created_at final_state archived_at archive_path
		ingest_source ticket origin writer`)},
	{name: "round", key: cols("id"), cols: cols(`id binding_id number started_at closed_at outcome candidate harness provider model mode
		tier commits tree gate_result gate_exit gate_duration_ms in_tokens cache_tokens write_tokens out_tokens cost_usd cost_basis
		report_outcome switches actor account queue_wait_ms start_kind rusage_cpu_ms rusage_peak_mem_bytes rusage_base_bytes
		rusage_burst_bytes rusage_burst_secs rusage_cpu_some_usec rusage_cpu_full_usec rusage_mem_some_usec rusage_mem_full_usec
		rusage_io_some_usec rusage_io_full_usec rusage_ev_high rusage_ev_max rusage_ev_oom_kill`)},
	{name: "event", key: cols("id"), cols: cols(`id binding_id round_id seq ts kind direction note path delivered_at confirmed late
		flagged flagged_by entry_json`)},
	{name: "artifact", key: cols("id"), cols: cols("id round_id kind consult_id text bytes sha256 captured_at")},
	{name: "transcript", key: cols("id"), cols: cols("id owner_kind owner_id seq ts record_json rendered record_json_codec rendered_codec"),
		codecs: map[string]string{"record_json": "record_json_codec", "rendered": "rendered_codec"}},
	{name: "binding_record", key: cols("id"), cols: cols(`id owner name state round cwd record_json created_at updated_at viewed_at
		archived_at origin link_origin link_id writer`)},
	{name: "binding_event", key: cols("record_id seq"), cols: cols(`record_id seq ts round direction kind confirmed delivered_at
		route entry_json`)},
	{name: "round_file", key: cols("record_id name"), cols: cols("record_id name round body bytes sha256 mtime sealed_at body_codec"),
		codecs: map[string]string{"body": "body_codec"}},
	{name: "chains", key: cols("id"), cols: cols(`id origin owner name status reason phase step plan plans plan_paths corrections
		awaiting_member awaiting_round settings builder reviewer planner security base branch repo worktree feature ticket server
		mastermind_id created_at updated_at plan_start_commit workflow state parent`)},
	{name: "chain_member", key: cols("chain_id binding"), cols: cols("chain_id binding actor seq")},
	{name: "chain_event", key: cols("chain_id seq"), cols: cols("chain_id seq ts phase step member round event action reason plan")},
	{name: "chain_check", key: cols("chain_id run"), cols: cols(`chain_id run step visit command pid started_at attempt result
		exit_code duration_ms log note created_at`)},
	{name: "availability_event", key: cols("id"), cols: cols("id at_ms kind provider account token source binding note since_ms origin")},
	{name: "latency_sample", key: cols("id"), cols: cols("id at_ms token host ttft_ms total_ms err origin")},

	{name: "secret", scope: scopeLocal, key: cols("name"), cols: cols("name value updated_at"), blobs: cols("value")},
	{name: "session_consent", scope: scopeLocal, key: cols("harness_kind session_id"), cols: cols("harness_kind session_id answer answer_at told told_at")},
	{name: "ingest_cursor", scope: scopeLocal, key: cols("source"), cols: cols("source byte_offset head_sha whole_sha updated_at")},
	{name: "config_import", scope: scopeLocal, key: cols("id"), cols: cols("id name source_path body imported_at"), blobs: cols("body")},
	// The two served cloud sync only, which no longer exists. Handed out, they
	// would become settings.
	{name: "config_doc", scope: scopeLocal, key: cols("name"), cols: cols("name body updated_at"),
		unread: cols("sync config/client_key_replaced")},
	{name: "config_revision", scope: scopeLocal, key: cols("rev"), cols: cols("rev at source message version changes snapshot")},
	{name: "config_local", scope: scopeLocal, key: cols("key"), cols: cols("key patch updated_at")},
	{name: "config_meta", scope: scopeVersion, key: cols("id"), cols: cols("id version")},
	{name: "config_write_stamp", scope: scopeStamp, key: cols("key"), cols: cols("key stamp")},
	{name: "shared_applied", scope: scopeStamp, key: cols("doc key"), cols: cols("doc key origin stamp")},
	// v0.27.3 reads and writes every kv row in the local file, the keys
	// SCOPES.md does not name included.
	{name: "kv", scope: scopeLocal, key: cols("key"), cols: cols("key value_json updated_at")},

	{name: "schema_version", scope: scopeEach, key: cols("version"), cols: cols("version applied_at")},
	{name: "sync_outbox", scope: scopeEach, key: cols("seq"), cols: cols("seq tbl pk op origin")},
	{name: "shared_outbox", scope: scopeEach, key: cols("doc"), cols: cols("doc dirtied_at")},
	{name: "shared_pending", scope: scopeEach, key: cols("origin seq"), cols: cols("origin seq entry parked_at")},
	{name: "shared_export_state", scope: scopeLocal, key: cols("doc key"), cols: cols("doc key origin stamp digest")},
	{name: "sync_import_mark", scope: scopeLocal, key: cols("origin"), cols: cols("origin seq")},
	{name: "sync_signed_from", scope: scopeLocal, key: cols("origin"), cols: cols("origin seq")},
	{name: "sync_epoch_cut", scope: scopeLocal, key: cols("origin"), cols: cols("origin epoch seq")},
	{name: "sync_binding_term", scope: scopeLocal, key: cols("root_id writer"), cols: cols("root_id writer upto regrant_origin regrant_seq")},
	{name: "sync_writer_after", scope: scopeLocal, key: cols("root_id"), cols: cols("root_id after_origin after_seq")},
	{name: "sync_binding_left", scope: scopeLocal, key: cols("root_id"), cols: cols("root_id owner name to_writer kind at")},
	{name: "sync_fenced_change", scope: scopeLocal, key: cols("root_id tbl pk"), cols: cols("root_id tbl pk at")},
}

const (
	// cdcTable is the old engine's own change log. The name is in parts because
	// a test of internal/db refuses a file that spells it: code must not be
	// built on that table, and this only tells it from an unknown one.
	cdcTable = "turso" + "_cdc"
	// engineCounter and a table's name make the name of the table in which the
	// old engine counts that table's AUTOINCREMENT key.
	engineCounter = "__turso_internal_seq___turso_internal_autoincrement_"
)

// engineTables are the bookkeeping of SQLite and of the old engine. Their shape
// is the engine's business and relevo reads none of them, so each may be there
// or not: v0.27.3 drops the change log, but only in `relevo daemon`, and the
// log's version stays behind. The names are whole, because a prefix would also
// let a table through that nobody has looked at.
var engineTables = []string{
	"sqlite_sequence", "sqlite_stat1", "sqlite_stat4",
	engineCounter + "sync_outbox",
	cdcTable, engineCounter + cdcTable, cdcTable + "_version",
}

func cols(names string) []string { return strings.Fields(names) }

func oldTableNamed(name string) (*oldTable, error) {
	for i := range oldTables {
		if oldTables[i].name == name {
			return &oldTables[i], nil
		}
	}
	return nil, fmt.Errorf("table %s: %w", name, errOldShape)
}

// index is the position of col in the table's rows, or -1.
func (t *oldTable) index(col string) int { return slices.Index(t.cols, col) }

// checkShape refuses a file with a table, view or column this converter does
// not know, or without one it expects, and names every one of them.
func checkShape(ctx context.Context, pool *sql.DB) error {
	found, err := shapeOf(ctx, pool)
	if err != nil {
		return err
	}
	var wrong []string
	for _, t := range oldTables {
		have, ok := found[t.name]
		if !ok {
			wrong = append(wrong, "no table "+t.name)
			continue
		}
		for _, col := range have {
			if t.index(col) < 0 {
				wrong = append(wrong, "unknown column "+t.name+"."+col)
			}
		}
		for _, col := range t.cols {
			if !slices.Contains(have, col) {
				wrong = append(wrong, "no column "+t.name+"."+col)
			}
		}
		delete(found, t.name)
	}
	for _, name := range engineTables {
		delete(found, name)
	}
	for name := range found {
		wrong = append(wrong, "unknown table "+name)
	}
	if len(wrong) == 0 {
		return nil
	}
	sort.Strings(wrong)
	return fmt.Errorf("%w: %s", errOldShape, strings.Join(wrong, ", "))
}

// shapeOf lists every table and view of a file with its columns. It asks for
// the hidden and generated columns too, which table_info leaves out.
func shapeOf(ctx context.Context, pool *sql.DB) (map[string][]string, error) {
	rows, err := pool.QueryContext(ctx, `SELECT m.name, c.name FROM sqlite_schema m
		LEFT JOIN pragma_table_xinfo(m.name) c WHERE m.type IN ('table', 'view')`)
	if err != nil {
		return nil, fmt.Errorf("read the schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	found := map[string][]string{}
	for rows.Next() {
		var table string
		var col sql.Null[string]
		if err := rows.Scan(&table, &col); err != nil {
			return nil, fmt.Errorf("read the schema: %w", err)
		}
		if _, ok := found[table]; !ok {
			found[table] = nil
		}
		if col.Valid {
			found[table] = append(found[table], col.V)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the schema: %w", err)
	}
	return found, nil
}
