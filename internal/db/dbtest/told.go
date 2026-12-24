package dbtest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// Every handle that a test closes has its rows compared with its list. This looks at the
// shared tables, and not at who wrote them: each row of this machine must be in the last
// entry about it. So a writer that changes a shared row and adds no entry is found by any
// test that uses it.
//
// What an entry may lag behind is written out again here, apart from the rules that make
// the entries: a binding and a chain that still go on, a round that is open, and a round
// whose last file is not saved yet.

// Why a column is in no entry.
const (
	untoldLocal  = "-local"      // about this machine alone
	untoldKey    = "-key"        // in the key of the entry, or decides whose the row is
	untoldParent = "-parent"     // repeats what another entry says
	untoldTime   = "-written at" // moves with every write
)

// ToldColumns is each table of the shared database with each of its columns: where the
// value of an entry has it, or why it has not. A table with no columns is local as a whole.
var ToldColumns = map[string]map[string]string{
	"setting": {
		"key": untoldKey, "machine": untoldKey, "value": "value", "stamp": "stamp", "removed": "removed",
		"updated_at": untoldTime,
		// The items of a list have their order as an item of its own.
		"position": untoldParent,
	},
	"usage_limit": {
		"scope": untoldKey, "subject": untoldKey, "machine": untoldKey, "value": "entries", "stamp": "stamp", "updated_at": untoldTime,
	},
	"project": {
		"id": untoldKey, "machine": untoldKey, "origin_url": "origin_url", "label": "label", "first_seen": "first_seen",
		"consent": "consent", "consent_at": "consent_at", "stamp": "stamp",
	},
	"binding": {
		"id": untoldKey, "machine": untoldKey, "owner": untoldKey, "name": "name", "project": "project", "project_url": "project_url",
		"feature": "feature", "ticket": "ticket", "state": "state", "round": "round", "mastermind_id": "mastermind_id", "server": "server",
		"created_at": "created_at", "finished_at": "finished_at", "removed_at": "removed", "doc": "doc",
		"link_machine": "link_machine", "link_id": "link_id",
		"cwd": untoldLocal, "local_doc": untoldLocal, "old_row": untoldLocal, "updated_at": untoldTime,
	},
	"round": roundColumns(),
	"event": {
		"binding_id": untoldKey, "seq": "seq", "entry": "entry",
		"round": untoldParent, "ts": untoldParent, "kind": untoldParent, "direction": untoldParent,
		"path": untoldLocal, "confirmed": untoldLocal, "delivered_at": untoldLocal, "route": untoldLocal, "admitted_at": untoldLocal, "old_entry": untoldLocal,
	},
	"round_file": {
		"binding_id": untoldKey, "round": untoldParent, "name": "name", "hash": "hash", "bytes": "bytes",
		// In the entry too, and no news when only it moves: that file was touched.
		"mtime": untoldTime,
	},
	"chain": {
		"id": untoldKey, "machine": untoldKey, "owner": untoldKey, "name": "name", "status": "status", "reason": "reason", "phase": "phase",
		"step": "step", "parent": "parent", "plan": "plan", "plans": "plans", "corrections": "corrections",
		"awaiting_member": "awaiting_member", "awaiting_round": "awaiting_round", "workflow": "workflow", "state": "state", "settings": "settings",
		"builder": "builder", "reviewer": "reviewer", "planner": "planner", "security": "security", "base": "base", "branch": "branch",
		"project": "project", "feature": "feature", "ticket": "ticket", "server": "server", "mastermind_id": "mastermind_id",
		"plan_start_commit": "plan_start_commit", "created_at": "created_at", "removed_at": "removed", "updated_at": untoldTime,
		"plan_paths": untoldLocal, "repo": untoldLocal, "worktree": untoldLocal, "round_settings": untoldLocal,
	},
	"chain_member": {"chain_id": untoldKey, "binding": "binding", "actor": "actor", "seq": "seq"},
	"chain_event": {
		"chain_id": untoldKey, "seq": "seq", "ts": "ts", "phase": "phase", "step": "step", "member": "member", "round": "round",
		"event": "event", "action": "action", "reason": "reason", "plan": "plan",
	},
	"chain_check": {
		"chain_id": untoldKey, "run": "run", "step": "step", "visit": "visit", "command": "command", "attempt": "attempt", "result": "result",
		"exit_code": "exit_code", "duration_ms": "duration_ms", "note": "note", "created_at": "created_at",
		"pid": untoldLocal, "started_at": untoldLocal, "log": untoldLocal,
	},
	"machine": {
		"id": untoldKey, "name": "name", "public_key": "public_key",
		// The other machines have these of a machine from the entry that brought it.
		"first_seen": untoldLocal, "introduced_by": untoldLocal, "removed_at": untoldLocal,
	},

	// The list itself, and what only this machine uses.
	"entry": nil, "list": nil, "store_meta": nil, "setting_local": nil, "setting_revision": nil, "setting_conflict": nil,
	"project_dir": nil, "session": nil, "served_round": nil,
	// What a limit was is in the entries of the limit; the line of its history stays here.
	"usage_limit_event": nil,
}

func roundColumns() map[string]string {
	out := map[string]string{"binding_id": untoldKey, "number": untoldKey, "machine": untoldKey, "owner": untoldKey, "owes_entry": untoldLocal}
	for _, c := range []string{"binding_name", "project", "project_url", "feature", "ticket", "mastermind_id", "server"} {
		out[c] = untoldParent
	}
	for _, c := range strings.Fields(`started_at closed_at outcome needs_owner candidate account harness provider model mode actor tier
		commits tree gate_result gate_exit gate_duration_ms in_tokens cache_tokens write_tokens out_tokens cost_usd cost_basis report_outcome
		switches queue_wait_ms start_kind rusage_cpu_ms rusage_peak_mem_bytes rusage_base_bytes rusage_burst_bytes rusage_burst_secs
		rusage_cpu_some_usec rusage_cpu_full_usec rusage_mem_some_usec rusage_mem_full_usec rusage_io_some_usec rusage_io_full_usec
		rusage_ev_high rusage_ev_max rusage_ev_oom_kill`) {
		out[c] = c
	}
	return out
}

// handWritten are the folders that a test opened a file of past the package db.
var handWritten sync.Map

// untold is what the closed databases had and did not tell of.
var untold toldWatch

type toldWatch struct {
	mu      sync.Mutex
	missing []string
}

// watchTold starts the watch. It must run before the tests do.
func watchTold() {
	db.SetCloseObserver(func(d *db.DB) {
		if _, ok := handWritten.Load(d.Dir()); ok || d.Machine() == "" {
			return
		}
		missing, err := Untold(d)
		if err != nil {
			missing = []string{err.Error()}
		}
		untold.mu.Lock()
		defer untold.mu.Unlock()
		for _, what := range missing {
			// The folder of a test has its name.
			untold.missing = append(untold.missing, d.Dir()+": "+what)
		}
	})
}

// check returns the exit code of a binary whose tests left these rows.
func (w *toldWatch) check() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.missing) == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "dbtest: the list of changes does not tell of %d thing(s) in the shared database:\n", len(w.missing))
	for _, what := range w.missing[:min(len(w.missing), 20)] {
		fmt.Fprintln(os.Stderr, "  "+what)
	}
	return 1
}

// teller compares the rows of one database with its list.
type teller struct {
	raw     queryer
	machine string
	last    map[entry.Kind]map[string]map[string]any
	// ends is the last entry about the end of each round. copied is whether the rows are another
	// machine's: it need not have told of an end last, as a binding that was done can go on.
	ends    map[string]map[string]any
	copied  bool
	missing []string
	// err is the first failure to read, after which nothing is compared.
	err error
}

type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// Untold returns the shared rows of this machine that its list does not tell of as they
// are. Another process may write between the two readings, so they are made again until
// the list has not moved.
func Untold(d *db.DB) ([]string, error) {
	raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
	if err != nil {
		return nil, err
	}
	defer func() { _ = raw.Close() }() // it was only read
	for {
		// A test may open one store as two machines, and the store has a list of one.
		own, ok, err := ownList(d)
		if err != nil || (ok && own.Machine != d.Machine()) {
			return nil, err
		}
		if _, err := entries(d); err != nil {
			return nil, err
		}
		list, err := said(d)
		if err != nil {
			return nil, err
		}
		missing, err := compare(raw, d.Machine(), list[d.Machine()], false)
		if err != nil || len(missing) == 0 {
			return missing, err
		}
		after, err := said(d)
		if err != nil || len(after[d.Machine()]) == len(list[d.Machine()]) {
			return missing, err
		}
	}
}

func compare(raw queryer, machine string, list []entry.Entry, copied bool) ([]string, error) {
	w := &teller{raw: raw, machine: machine, last: map[entry.Kind]map[string]map[string]any{}, ends: map[string]map[string]any{}, copied: copied}
	for _, e := range list {
		value, ok := parse(string(e.Value)).(map[string]any)
		if !ok {
			return nil, fmt.Errorf("entry %d is no object: %s", e.Number, e.Value)
		}
		if w.last[e.Kind] == nil {
			w.last[e.Kind] = map[string]map[string]any{}
		}
		w.last[e.Kind][e.Key] = value
		if value["phase"] == "finished" || value["phase"] == "later" {
			w.ends[e.Key] = value
		}
	}
	w.items()
	w.bindings()
	w.chains()
	return w.missing, w.err
}

// items checks what is told as a whole at every change.
func (w *teller) items() {
	for _, r := range w.rows("setting", `machine = ?`, w.machine) {
		w.same(entry.KindSetting, "setting", r, text(r["key"]), w.value(entry.KindSetting, text(r["key"])))
	}
	for _, r := range w.rows("usage_limit", `machine = ? AND scope <> '`+db.ServeScope+`'`, w.machine) {
		key := text(r["scope"]) + "/" + text(r["subject"])
		w.same(entry.KindLimit, "usage_limit", r, key, w.value(entry.KindLimit, key))
	}
	// A project that only clients of this server have is no more news than their bindings.
	for _, r := range w.rows("project", `machine = ? AND (id NOT IN (SELECT project FROM binding WHERE project IS NOT NULL)
			OR id IN (SELECT project FROM binding WHERE owner = ''))`, w.machine) {
		w.same(entry.KindProject, "project", r, text(r["id"]), w.value(entry.KindProject, text(r["id"])))
	}
	if len(w.last) > 0 {
		for _, r := range w.rows("machine", `id = ?`, w.machine) {
			w.same(entry.KindMachine, "machine", r, w.machine, w.value(entry.KindMachine, w.machine))
		}
	}
}

func (w *teller) bindings() {
	for _, r := range w.rows("binding", `machine = ? AND owner = ''`, w.machine) {
		id := text(r["id"])
		told, on := w.value(entry.KindBinding, id), number(r["round"])
		over := r["state"] == "done" || r["removed_at"] != nil
		if !over {
			r = only(r, "project", "project_url", "feature", "ticket", "name", "created_at")
		}
		w.same(entry.KindBinding, "binding", r, id, told)
		for _, round := range w.rows("round", `binding_id = ? AND number >= 1`, id) {
			w.round(id, round, over || number(round["number"]) < on)
		}
	}
}

// round checks one round, whose last news may wait for a file when it is closed. Of an open
// one only its beginning and what it waits for are told.
func (w *teller) round(id string, r map[string]any, closed bool) {
	n := number(r["number"])
	key := fmt.Sprintf("%s/%d", id, n)
	if !closed {
		prompts := w.rows("event", `binding_id = ? AND round = ? AND kind IN ('prompt', 'plan')`, id, n)
		if len(prompts) == 0 && r["needs_owner"] == nil {
			return
		}
		told := w.value(entry.KindRound, key)
		if told == nil || r["needs_owner"] != nil {
			w.same(entry.KindRound, "round", only(r, "needs_owner"), key, inner(told, "row"))
		}
		return
	}
	told := w.value(entry.KindRound, key)
	if told != nil && told["phase"] != "finished" && told["phase"] != "later" && !w.copied {
		w.missing = append(w.missing, fmt.Sprintf("the end of round %s", key))
		return
	}
	if number(r["owes_entry"]) == 1 {
		return
	}
	w.same(entry.KindRound, "round", r, key, inner(told, "row"))
	w.list(entry.KindRound, "event", `binding_id = ? AND round = ? ORDER BY seq`, key, w.ends[key]["events"], id, n)
	w.list(entry.KindRound, "round_file", `binding_id = ? AND round = ? ORDER BY name`, key, w.ends[key]["files"], id, n)
}

func (w *teller) chains() {
	for _, r := range w.rows("chain", `machine = ? AND owner = ''`, w.machine) {
		id := text(r["id"])
		told := w.value(entry.KindChain, id)
		if r["status"] == "running" && r["removed_at"] == nil {
			w.same(entry.KindChain, "chain", only(r, "name", "status", "project", "feature", "ticket", "created_at"), id, told)
			continue
		}
		w.same(entry.KindChain, "chain", r, id, told)
		w.list(entry.KindChain, "chain_member", `chain_id = ? ORDER BY seq, binding`, id, told["members"], id)
		w.list(entry.KindChain, "chain_event", `chain_id = ? ORDER BY seq`, id, told["events"], id)
		w.list(entry.KindChain, "chain_check", `chain_id = ? ORDER BY run`, id, told["checks"], id)
	}
}

func (w *teller) value(kind entry.Kind, key string) map[string]any { return w.last[kind][key] }

// list compares the rows of one table with a list in an entry.
func (w *teller) list(kind entry.Kind, table, where, key string, told any, args ...any) {
	rows := w.rows(table, where, args...)
	items, _ := told.([]any)
	if len(rows) != len(items) {
		w.missing = append(w.missing, fmt.Sprintf("%d rows of %s in %s %s, which has %d", len(rows), table, kind, key, len(items)))
		return
	}
	for i, r := range rows {
		item, _ := items[i].(map[string]any)
		w.same(kind, table, r, fmt.Sprintf("%s, %s %d", key, table, i+1), item)
	}
}

// same compares one row with the object that tells of it, nil for one there is no entry of.
func (w *teller) same(kind entry.Kind, table string, row map[string]any, key string, told map[string]any) {
	if told == nil {
		w.missing = append(w.missing, fmt.Sprintf("%s %s at all", kind, key))
		return
	}
	url, _ := row["origin_url"].(string)
	for _, c := range slices.Sorted(maps.Keys(row)) {
		path := ToldColumns[table][c]
		// The label of such a project is made from the remote as it is told.
		if strings.HasPrefix(path, "-") || (c == "label" && toldRemote(url) != url) {
			continue
		}
		is, says := row[c], told[path]
		if s, ok := is.(string); ok && remoteColumns[c] {
			is = toldRemote(s)
		}
		if is, says := w.plain(is), w.plain(says); !reflect.DeepEqual(is, says) {
			w.missing = append(w.missing, fmt.Sprintf("%s %s: %s.%s is %v and the entry says %v", kind, key, table, c, is, says))
		}
	}
}

// stateFile is the path of a file of a chain or a round, which an entry gives without the
// folder it lies in.
var stateFile = regexp.MustCompile(`^/(?:.*?/)?(\.chains/.*|[^/]+/(?:out/)?\d{3,}-.*)$`)

// remoteColumns have the remote of a repository, in a row or in a document.
var remoteColumns = map[string]bool{"origin_url": true, "project_url": true}

// aDirectory is a remote that only one machine can reach, and aLogin what comes before the
// host of one that all can.
var (
	aDirectory = regexp.MustCompile(`^(?:file:|[^:]*/|[^:]*$)`)
	aLogin     = regexp.MustCompile(`^([a-z+]+://)?[^/]*@`)
)

// toldRemote is what an entry says of a remote. No test has one in a form beyond these.
func toldRemote(stored string) string {
	if aDirectory.MatchString(stored) {
		return ""
	}
	return aLogin.ReplaceAllString(stored, "$1")
}

// plain gives a column and what an entry says of it the same form: nothing, zero, false and
// empty are one, a document is what it says and a time of writing in it is left out.
func (w *teller) plain(v any) any {
	switch v := v.(type) {
	case nil:
		return ""
	case int64, float64, json.Number:
		if s := fmt.Sprint(v); s != "0" {
			return s
		}
		return ""
	case bool:
		if v {
			return "1"
		}
		return ""
	case string:
		if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
			if doc := parse(v); doc != nil {
				return w.plain(doc)
			}
		}
		if m := stateFile.FindStringSubmatch(v); m != nil {
			return m[1]
		}
		if v == "0" || v == "null" {
			return ""
		}
		return v
	case []any:
		out := make([]any, 0, len(v))
		for _, e := range v {
			out = append(out, w.plain(e))
		}
		return out
	case map[string]any:
		return w.plainObject(v)
	}
	return v
}

func (w *teller) plainObject(v map[string]any) map[string]any {
	out := map[string]any{}
	for k, e := range v {
		if k == "updated_at" || k == "log_path" {
			continue
		}
		if s, ok := e.(string); ok && remoteColumns[k] {
			if e = toldRemote(s); e == "" {
				continue
			}
		}
		out[k] = w.plain(e)
	}
	return out
}

// rows returns the rows of one table, none once a reading failed.
func (w *teller) rows(table, where string, args ...any) (out []map[string]any) {
	if w.err != nil {
		return nil
	}
	out, err := w.read(table, where, args...)
	if err != nil {
		w.err = fmt.Errorf("rows of %s: %w", table, err)
	}
	return out
}

func (w *teller) read(table, where string, args ...any) (out []map[string]any, err error) {
	columns := slices.Sorted(maps.Keys(ToldColumns[table]))
	res, err := w.raw.Query(`SELECT `+strings.Join(columns, ", ")+` FROM `+table+` WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Close() }() // what it read is checked below
	for res.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := res.Scan(targets...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range columns {
			row[c] = values[i]
		}
		out = append(out, row)
	}
	return out, res.Err()
}

func parse(doc string) any {
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	return v
}

func inner(v map[string]any, key string) map[string]any {
	out, _ := v[key].(map[string]any)
	return out
}

func only(row map[string]any, columns ...string) map[string]any {
	out := map[string]any{}
	for _, c := range columns {
		out[c] = row[c]
	}
	return out
}

func text(v any) string { return fmt.Sprint(v) }

func number(v any) int {
	n, _ := v.(int64)
	return int(n)
}
