package convert

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/remote"
)

type fieldz = map[string]any

func row(table string, values fieldz) oldfixture.Row {
	return oldfixture.Row{Table: table, Values: values}
}

const (
	gitURL    = "https://example.com/team/app.git"
	clientDir = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
)

func clientOwner(t testing.TB) string {
	t.Helper()
	id, ok := remote.IDFromDir(clientDir)
	if !ok {
		t.Fatal("the folder names no client")
	}
	return string(id)
}

func jsonText(t testing.TB, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func later(d time.Duration) string { return oldfixture.Stored(oldfixture.Start.Add(d)) }

// everything holds at least one row for each rule the converter has, and a value in
// every column of the old tables that says something.
func everything(t testing.TB) oldfixture.Spec {
	t.Helper()
	s := oldfixture.Zen(t)
	s.Shared = append(s.Shared, work(t)...)
	s.Shared = append(s.Shared, around()...)
	for _, r := range settingsRows(t) {
		if r.Table == "config_doc" || r.Table == "config_write_stamp" || r.Table == "shared_applied" || r.Table == "kv" {
			// Zen has a small one of some of these.
			for i, was := range s.Local {
				if was.Table == r.Table && was.Values["name"] == r.Values["name"] && was.Values["key"] == r.Values["key"] && was.Values["doc"] == r.Values["doc"] {
					s.Local = append(s.Local[:i:i], s.Local[i+1:]...)
					break
				}
			}
		}
		s.Local = append(s.Local, r)
	}
	// Transcripts in the local file, of which one is in both, as a run that was cut off
	// half way leaves them.
	for _, r := range s.Shared {
		if r.Table == "transcript" && r.Values["id"] == "tl-5" {
			s.Local = append(s.Local, r, row("transcript", fieldz{"id": "tl-6", "owner_kind": "round", "owner_id": "his-full-r3", "seq": 2, "record_json": "from the other file",
				"rendered": "shown"}))
		}
	}
	for name, body := range map[string]string{
		"full/004-report.md":             "beside the folder for output",
		"full/out/004-report.md":         "where the runner put it",
		"full/001-report.md":             "not what the row holds",
		"full/out/004-reader/notes/a.md": "an artifact",
		"full/004-diff.patch":            "a name only rows have",
		"full/out/.hidden":               "no file of a round",
		"nobody/001-report.md":           "a binding nothing tells of",
		"serve/bindings/" + clientDir + "/served/out/002-report.md":     "a client's",
		"serve/bindings/" + clientDir + "/served/002-prompt.md":         "a client's prompt",
		"serve/bindings/" + clientDir + "/served/out/002-reader/new.md": "a client's artifact",
	} {
		s.Loose[name] = []byte(body)
	}
	return s
}

// work are bindings with every field, their rounds, files and chains.
func work(t testing.TB) []oldfixture.Row {
	t.Helper()
	full := oldfixture.Binding{Name: "full", Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 10), RecordID: "rec-full", HistoryID: "his-full",
		Rounds: []int{1, 2, 3}, Events: fullLog(),
		Record: fieldz{"record_json": jsonText(t, fullDocument()), "state": "active", "round": 4, "viewed_at": later(time.Hour), "link_origin": oldfixture.Other, "link_id": "linked"},
		History: fieldz{"repo_id": "repo-app", "mastermind_id": "mm-2", "feature": "stores", "ticket": "#12", "tier": "deep", "gate": "make check", "branch": "relevo/full",
			"base_commit": "abc123", "worktree": "/w/full", "forked_from_binding_id": "his-api", "forked_from_round": 2, "archive_path": "/old/archive.json",
			"server": "contabo", "final_state": "needs_you"}}
	served := oldfixture.Binding{Name: "served", Owner: clientOwner(t), Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 11), RecordID: "rec-served",
		HistoryID: "his-served", Rounds: []int{1, 2}, Events: oldfixture.Log(1, 2, 3),
		Record: fieldz{"round": 3, "record_json": jsonText(t, fieldz{"format": 3, "name": "served", "cwd": "/srv/served", "round": 3, "state": "active", "owner": clientOwner(t),
			"runner": fieldz{"kind": "codex", "mode": "headless"}, "planner": fieldz{"kind": "remote"}, "created_at": later(264 * time.Hour),
			"serve": fieldz{"bare_repo": "/srv/repo.git", "closed_round": 2, "acked_round": 1, "last_seen": later(265 * time.Hour)}})}}
	// A client's binding whose server kept no word of which rounds it closed, at work
	// on its second.
	working := oldfixture.Binding{Name: "working", Owner: clientOwner(t), Created: oldfixture.Start.AddDate(0, 0, 11), RecordID: "rec-working", HistoryID: "his-working",
		Rounds: []int{1, 2}, Events: oldfixture.Log(1, 2),
		Record: fieldz{"round": 2, "viewed_at": later(266 * time.Hour), "origin": oldfixture.Other}}
	// The same when it is done, in a directory no old row has and no remote.
	closed := working
	closed.Name, closed.RecordID, closed.HistoryID = "closed", "rec-closed", "his-closed"
	closed.Record = fieldz{"round": 2, "state": "done", "record_json": jsonText(t, fieldz{"name": "closed", "state": "done", "halt": "long over", "cwd": "/srv/closed", "round": 2,
		"owner": clientOwner(t), "runner": fieldz{"kind": "codex"}, "repo_ref": fieldz{"common_dir": "/w/alone/.git"}})}
	closed.History = fieldz{"repo_id": "repo-nowhere"}
	// A record that names its directory alone, which has a remote by now.
	moved := oldfixture.Binding{Name: "moved", Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 15), RecordID: "rec-moved", Events: oldfixture.Log(1),
		Record: fieldz{"record_json": jsonText(t, fieldz{"name": "moved", "state": "active", "cwd": "/w/app", "round": 1, "builder": fieldz{"kind": "claude"},
			"repo_ref": fieldz{"common_dir": "/w/app/.git"}, "consults": []any{fieldz{"id": "c1", "actor": "reader"}, fieldz{"id": "c2", "role": "writer"}}})}}
	// Two that wait for their owner: the history has the round of one, not of the other.
	halted := oldfixture.Binding{Name: "halted", Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 16), RecordID: "rec-halted", HistoryID: "his-halted",
		Rounds: []int{1, 2}, Events: oldfixture.Log(1, 2)}
	// Its record says nothing of a session, and another repository than the history.
	halted.History = fieldz{"mastermind_id": "mm-2", "repo_id": "repo-app", "branch": []byte("stored as a blob")}
	halted.Record = fieldz{"state": "needs_you", "round": 2, "record_json": jsonText(t, fieldz{"name": "halted", "state": "needs_you", "halt": "no report", "cwd": "/w/halted", "round": 2,
		"repo_ref": fieldz{"origin_url": "https://example.com/team/new.git", "common_dir": "/w/moved/.git"}})}
	alone := halted
	alone.Name, alone.RecordID, alone.HistoryID, alone.Rounds = "alone", "rec-alone", "", nil
	alone.Record = fieldz{"state": "broken", // the document is what the store goes by
		"round": 2, "record_json": jsonText(t, fieldz{"name": "alone", "state": "needs_you", "halt": "no answer", "cwd": "/w/alone", "round": 2})}
	// Two live records of one name: the older is from before rows named a machine.
	twinA := oldfixture.Binding{Name: "twin", Created: oldfixture.Start.AddDate(0, 0, 12), RecordID: "rec-twin-a", Events: oldfixture.Log(1)}
	twinB := oldfixture.Binding{Name: "twin", Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 13), RecordID: "rec-twin-b", Events: oldfixture.Log(1)}
	twinB.Record = fieldz{"record_json": jsonText(t, fieldz{"name": "twin", "state": "active", "cwd": "/w/twin", "round": 1, "runner": fieldz{"kind": "claude"},
		"repo_ref": fieldz{"common_dir": "/w/alone/.git"}, "actor": "reader", "shape": "reader"})}
	done := oldfixture.Binding{Name: "done", Machine: oldfixture.Other, Created: oldfixture.Start.AddDate(0, 0, 14), RecordID: "rec-done", Events: oldfixture.Log(1),
		Record: fieldz{"state": "done", "origin": oldfixture.Self, "record_json": jsonText(t, fieldz{"name": "done", "state": "done", "cwd": "/w/done", "round": 2,
			"runner": fieldz{"kind": "claude"}, "repo_ref": fieldz{"origin_url": "https://example.com/only/here.git", "common_dir": "/w/here/.git"}})}}
	lost := oldfixture.Binding{Name: "lost", Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 15), HistoryID: "his-lost", Rounds: []int{1},
		Events: []oldfixture.Event{{Round: 1, After: time.Minute, Kind: "prompt", Direction: "to_runner",
			JSON: `{"round":1,"kind":"prompt","path":"/w/lost/001-prompt.md","route":"mod","admitted_at":"2026-10-16T09:01:00.5Z","confirmed":true,"own":1}`}},
		History: fieldz{"feature": "lost work", "ticket": "ABC-1", "server": "zen", "tier": "fast", "repo_id": "repo-app", "archived_at": later(400 * time.Hour),
			"branch": "caf\xe9"}}
	// The direction to a runner was called otherwise once. Each log may have either word.
	words := oldfixture.Binding{Name: "words", Machine: oldfixture.Self, Created: oldfixture.Start.AddDate(0, 0, 17), RecordID: "rec-words", HistoryID: "his-words",
		Rounds: []int{1, 2, 3, 4}, Events: append(oldfixture.Log(1, 2, 3, 4), oldfixture.Event{Round: 4, After: 5 * time.Hour, Kind: "pick", Direction: "to_builder", HistoryOnly: true})}
	var rows []oldfixture.Row
	for _, b := range []oldfixture.Binding{full, served, working, closed, moved, halted, alone, twinA, twinB, done, lost, words} {
		rows = append(rows, b.Rows(t)...)
	}
	for i := range rows {
		switch v := rows[i].Values; {
		case rows[i].Table == "round" && v["id"] == "his-full-r1":
			maps.Copy(v, fullRound())
		case rows[i].Table == "round" && v["id"] == "his-served-r2":
			v["closed_at"] = later(270 * time.Hour)
		case rows[i].Table == "event" && v["id"] == "his-full-e1":
			maps.Copy(v, fieldz{"note": "only its row has this", "delivered_at": later(250 * time.Hour), "path": "/w/full/else", "confirmed": 1, "late": 1, "flagged": 3, "flagged_by": "checker"})
		case rows[i].Table == "binding_event" && v["record_id"] == "rec-full" && v["seq"] == 2:
			maps.Copy(v, fieldz{"confirmed": 1, "delivered_at": later(251 * time.Hour), "route": "mod"})
		case rows[i].Table == "binding_record" && v["id"] == "rec-twin-b":
			v["updated_at"] = later(400 * time.Hour)
		case rows[i].Table == "binding_event" && v["record_id"] == "rec-words" && (v["seq"] == 1 || v["seq"] == 3),
			rows[i].Table == "event" && v["binding_id"] == "his-words" && (v["seq"] == 2 || v["seq"] == 4):
			v["direction"] = "to_builder"
			v["entry_json"] = strings.Replace(v["entry_json"].(string), "to_runner", "to_builder", 1)
		}
	}
	rows = append(rows, filesOf(t)...)
	rows = append(rows,
		// A document with bytes that are no UTF-8, and a history that has only the row's word
		// for the round.
		row("binding_record", fieldz{"id": "rec-latin", "owner": "", "name": "latin", "state": "active", "cwd": "/w/latin", "origin": oldfixture.Self,
			"record_json": "{\"name\":\"latin\",\"cwd\":\"/w/latin\",\"state\":\"active\",\"feature\":\"caf\xe9\",\"builder\":{\"kind\":\"claude\"}}",
			"created_at":  later(380 * time.Hour), "updated_at": later(380 * time.Hour)}),
		row("event", fieldz{"id": "his-lost-e9", "binding_id": "his-lost", "round_id": "his-lost-r1", "seq": 9, "ts": later(390 * time.Hour), "kind": "note", "direction": "to_planner",
			"path": "/w/lost/note", "entry_json": `{"kind":"note"}`}),
		// Keys that are also columns, that say nothing.
		row("binding_event", fieldz{"record_id": "rec-latin", "seq": 1, "round": 1, "ts": later(380 * time.Hour), "kind": "note", "direction": "to_planner",
			"entry_json": `{"round":1,"kind":"note","path":null,"route":"","confirmed":false,"admitted_at":null}`}))
	return append(rows, chainRows(t)...)
}

func fullLog() []oldfixture.Event {
	log := oldfixture.Log(1, 2, 3, 4)
	log[0].JSON = `{"ts":"2026-10-11T09:01:00Z","round":1,"direction":"to_runner","kind":"prompt","path":"/w/full/001-prompt.md","payload":"a <b> & c","unknown_to_us":{"deep":[1,2.50]}}`
	log[1].JSON = `{"round":1,"kind":"report","path":"/w/full/001-report.md","delivered_at":"2026-10-11T10:00:00.123456Z","confirmed":false,"route":"old","admitted_at":"2026-10-11T09:20:00.2504Z"}`
	log[1].History = `{"round":1,"kind":"report","path":"/w/full/001-report.md","note":"an older word"}`
	log[4].LiveOnly = true
	return append(log, oldfixture.Event{Round: 3, After: 30 * time.Minute, Kind: "pick", Direction: "to_planner", HistoryOnly: true,
		JSON: `{"round":3,"kind":"pick","path":"/w/full/pick","candidate":"sonnet"}`})
}

// fullDocument is a record with the fields that need care: renamed ones, one nobody
// knows, live ones, places on this machine, and values that say nothing.
func fullDocument() fieldz {
	at := func(h int) string { return oldfixture.Start.Add(time.Duration(h) * time.Hour).Format(time.RFC3339Nano) }
	return fieldz{
		"format": 3, "name": "full", "cwd": "/w/full", "subdir": "", "round": 4, "state": "active", "owner": "", "feature": "stores", "ticket": "#12",
		"planner": fieldz{"kind": "claude", "session_id": "s-2", "cwd": "/w"}, "planner_id": "mm-2",
		"builder": fieldz{"kind": "claude", "mode": "remote", "server": "contabo", "session_id": "run-1", "pid": 4242, "stream_offset": 10, "stream_round": 4,
			"remote_status": "running", "nobody_knows": "a value"},
		"builder_candidate": "sonnet", "role": "builder", "account": "work", "tier": "deep", "gate": "make check", "worktree": "/w/full", "repo": "/w/app",
		"branch": "relevo/full", "base": "abc123", "forked_from": "api", "forked_at_round": 2, "round_cap": 20, "round_timeout_ms": 3600000,
		"round_started_at": at(1), "builder_missing_since": "0001-01-01T00:00:00Z", "stalled_since": "0001-01-01T00:00:00Z", "created_at": at(240), "updated_at": at(241),
		"repo_ref":       fieldz{"origin_url": gitURL, "common_dir": "/w/app/.git"},
		"progress":       fieldz{"tree": "t1", "tree_at": at(2), "sampled_at": at(3), "cpu_ticks": 77},
		"consults":       []any{fieldz{"id": "aabbccdd", "role": "reviewer", "round": 1, "state": "done", "endpoint": fieldz{"kind": "codex"}, "ask_path": "/w/full/ask"}},
		"round_excluded": []any{"opus", "gpt"}, "edges": []any{}, "from_the_future": fieldz{"a": []any{1, "two", nil, false}},
	}
}

func fullRound() fieldz {
	out := fieldz{"closed_at": later(250 * time.Hour), "outcome": "reported", "candidate": "sonnet", "harness": "claude", "provider": "anthropic", "model": "m",
		"mode": "headless", "tier": "deep", "commits": 2, "tree": "clean", "gate_result": "green", "gate_exit": 0, "cost_usd": "0.10", "cost_basis": "list",
		"report_outcome": "done", "switches": 1, "actor": "builder", "account": "work", "start_kind": "fresh"}
	for i, name := range strings.Fields(`gate_duration_ms in_tokens cache_tokens write_tokens out_tokens queue_wait_ms rusage_cpu_ms rusage_peak_mem_bytes rusage_base_bytes
		rusage_burst_bytes rusage_burst_secs rusage_cpu_some_usec rusage_cpu_full_usec rusage_mem_some_usec rusage_mem_full_usec rusage_io_some_usec
		rusage_io_full_usec rusage_ev_high rusage_ev_max rusage_ev_oom_kill`) {
		out[name] = 1000 + i
	}
	return out
}

func filesOf(t testing.TB) []oldfixture.Row {
	t.Helper()
	file := func(record, name string, round int, body []byte) oldfixture.Row {
		sum := sha256.Sum256(body)
		return row("round_file", fieldz{"record_id": record, "name": name, "round": round, "body": body, "bytes": len(body),
			"sha256": hex.EncodeToString(sum[:]), "mtime": "2026-10-11T10:00:00.123456789Z", "sealed_at": later(252 * time.Hour)})
	}
	artifact := func(id, round, kind, consult, text string) oldfixture.Row {
		return row("artifact", fieldz{"id": id, "round_id": round, "kind": kind, "consult_id": consult, "text": text, "bytes": len(text), "sha256": "x", "captured_at": later(253 * time.Hour)})
	}
	stream := "{\"type\":\"a\"}\n{\"type\":\"b\"}\n"
	rows := []oldfixture.Row{
		file("rec-full", "001-plan.md", 1, []byte("the prompt")),
		file("rec-full", "001-report.md", 1, []byte("the report")),
		file("rec-full", "001-runner.jsonl", 1, []byte(stream)),
		file("rec-full", "002-prompt.md", 2, []byte("the second prompt")),
		file("rec-full", "002-reader/out/deep.md", 2, []byte("in a folder")),
		file("rec-full", "002-prompt.history.md", 2, []byte("a name that is taken already")),
		artifact("ar-prompt", "his-full-r1", "prompt", "", "the prompt"),
		artifact("ar-report", "his-full-r1", "report", "", "another report"),
		artifact("ar-prompt-2", "his-full-r2", "prompt", "", "another second prompt"),
		artifact("ar-findings", "his-full-r1", "findings", "aabbccdd", "what it found"),
		artifact("ar-ask", "his-full-r1", "ask", "aabbccdd", "what it was asked"),
	}
	for i, kind := range []string{"diff", "drift", "gate_log", "question", "answer"} {
		rows = append(rows, artifact(fmt.Sprint("ar-", kind), "his-full-r2", kind, "", strings.Repeat(kind, i+1)))
	}
	line := func(id, round string, seq int, text, shown string) oldfixture.Row {
		return row("transcript", fieldz{"id": id, "owner_kind": "round", "owner_id": round, "seq": seq, "ts": later(250 * time.Hour), "record_json": text, "rendered": shown})
	}
	return append(rows,
		line("tl-1", "his-full-r1", 0, `{"type":"a"}`, "said a"), line("tl-2", "his-full-r1", 1, `{"type":"b"}`, ""),
		line("tl-3", "his-full-r2", 0, "", "only shown"), line("tl-4", "his-full-r3", 0, "no json", ""), line("tl-5", "his-full-r3", 1, "", ""))
}

func chainRows(t testing.TB) []oldfixture.Row {
	chain := func(id, name, machine, updated string) oldfixture.Row {
		return row("chains", fieldz{"id": id, "origin": machine, "name": name, "status": "halted", "reason": "why", "phase": "review", "step": "send", "plan": 1, "plans": 2,
			"plan_paths": `["/w/p1.md","/w/p2.md"]`, "corrections": 1, "awaiting_member": "full", "awaiting_round": 3, "settings": `{"cap":3,"round_settings":{"tier":"deep"}}`,
			"builder": "full", "reviewer": "late", "planner": "older", "security": "gone", "base": "main", "branch": "relevo/full", "repo": "/w/app", "worktree": "/w/full",
			"feature": "stores", "ticket": "#12", "server": "contabo", "mastermind_id": "mm-1", "created_at": later(240 * time.Hour), "updated_at": updated,
			"plan_start_commit": "abc", "workflow": `{"w":1}`, "state": `{"s":1}`, "parent": "par"})
	}
	plain := chain("ch-2", "plain", oldfixture.Self, later(300*time.Hour))
	plain.Values["settings"], plain.Values["builder"] = `{ "cap": 3 }`, "unknown"
	older := chain("ch-00", "early", "", later(100*time.Hour))
	older.Values["settings"], older.Values["server"], older.Values["owner"] = "", "caf\xe9", clientOwner(t)
	return []oldfixture.Row{
		older, chain("ch-1", "chain", oldfixture.Self, later(300*time.Hour)), chain("ch-0", "chain", "", later(200*time.Hour)), plain,
		row("chain_member", fieldz{"chain_id": "ch-1", "binding": "full", "actor": "builder", "seq": 1}),
		row("chain_event", fieldz{"chain_id": "ch-1", "seq": 1, "ts": later(240 * time.Hour), "phase": "build", "step": "send", "member": "full", "round": 1, "event": `{"kind":"x"}`,
			"action": `{"kind":"y"}`, "reason": "r", "plan": 1}),
		row("chain_check", fieldz{"chain_id": "ch-1", "run": 1, "step": "gate", "visit": 1, "command": "make", "pid": 7, "started_at": 8, "attempt": 1, "result": "green", "exit_code": 2,
			"duration_ms": 9, "log": "/w/full/001-check-001.log", "note": "n", "created_at": later(240 * time.Hour)}),
	}
}

// around are the repositories, sessions and limits.
func around() []oldfixture.Row {
	event := func(id, kind, note string) oldfixture.Row {
		return row("availability_event", fieldz{"id": id, "at_ms": 1790000000000, "kind": kind, "provider": "anthropic", "account": "work", "token": "sonnet", "source": "runner",
			"binding": "full", "note": note, "since_ms": 1780000000000, "origin": oldfixture.Self})
	}
	return []oldfixture.Row{
		row("repo", fieldz{"id": "repo-app", "origin_url": gitURL, "common_dir": "/w/app/.git", "first_seen": later(time.Hour), "origin": oldfixture.Self,
			"mastermind_consent": "yes", "consent_at": later(2 * time.Hour)}),
		// The other machine saw it first and answered later. This one's answer stands.
		row("repo", fieldz{"id": "repo-app-o", "origin_url": gitURL, "common_dir": "/o/app/.git", "first_seen": later(0), "origin": oldfixture.Other,
			"mastermind_consent": "no", "consent_at": later(9 * time.Hour)}),
		// Two directories whose remote was changed after rows named their machine.
		row("repo", fieldz{"id": "repo-was", "origin_url": "https://example.com/team/was.git", "common_dir": "/w/app/.git", "first_seen": later(time.Minute), "origin": ""}),
		row("repo", fieldz{"id": "repo-new", "origin_url": "https://example.com/team/new.git", "common_dir": "/w/moved/.git", "first_seen": later(2 * time.Hour), "origin": oldfixture.Self}),
		row("repo", fieldz{"id": "repo-old", "origin_url": "https://example.com/team/old.git", "common_dir": "/w/moved/.git", "first_seen": later(3 * time.Hour), "origin": ""}),
		row("repo", fieldz{"id": "repo-bare", "common_dir": "/srv/repo.git", "first_seen": later(3 * time.Hour), "origin": ""}),
		row("mastermind", fieldz{"id": "mm-1", "harness_kind": "claude", "session_id": "s-1", "transcript_locator": "/t/1", "first_seen": later(time.Hour), "last_seen": later(2 * time.Hour), "origin": ""}),
		row("mastermind", fieldz{"id": "mm-1b", "harness_kind": "claude", "session_id": "s-1", "transcript_locator": "/t/1b", "first_seen": later(0), "last_seen": later(5 * time.Hour), "origin": oldfixture.Self}),
		row("mastermind", fieldz{"id": "mm-2", "harness_kind": "claude", "session_id": "s-2", "first_seen": later(0), "last_seen": later(5 * time.Hour), "origin": oldfixture.Self}),
		event("av-1", "rate_limited", "out of room in "+workDir+" with "+aSecret),
		event("av-2", "spawn_failed", "cannot start in "+workDir),
		row("latency_sample", fieldz{"id": "la-1", "at_ms": 1790000000000, "token": "sonnet", "host": "zen", "ttft_ms": 5, "total_ms": 6, "err": "e", "origin": oldfixture.Self}),
	}
}

const (
	workDir = "/home/somebody/.claude-work"
	// aSecret has the shape of a key and opens nothing.
	aSecret = "sk-ant-api03-" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

func settingsRows(t testing.TB) []oldfixture.Row {
	t.Helper()
	at := later(5 * time.Hour)
	doc := func(name, body string) oldfixture.Row {
		return row("config_doc", fieldz{"name": name, "body": body, "updated_at": at})
	}
	kv := func(key, value string) oldfixture.Row {
		return row("kv", fieldz{"key": key, "value_json": value, "updated_at": "2026-10-01T09:00:00.123456789Z"})
	}
	limit := func(kind, note string) fieldz {
		return fieldz{"kind": kind, "subject": "anthropic@work", "at": later(6 * time.Hour), "note": note, "source": "runner", "odd": 1.50}
	}
	rows := []oldfixture.Row{
		doc("policy", `{"max_rounds":3,"notify":{"a":1},"serve":{"listen":":1","isolation":"none","isolation_image":"i"}}`),
		doc("candidates", `[{"name":"sonnet","harness":"claude","provider":"anthropic","model":"m","extra":1.50},{"harness":"codex","provider":"openai","model":"gpt"}]`),
		doc("accounts", `[{"name":"work","harness":"claude","Config_Dir":"`+workDir+`"},{"name":"home","harness":"claude"}]`),
		doc("actors", `{"builder":{"agent":"plan-executor","candidates":["sonnet"]},"reader":{"agent":"reviewer","shape":"reader","candidates":["sonnet"]}}`),
		doc("servers", `{}`), doc("hooks", `{"x":"y"}`), doc("workflows", `{}`), doc("themes", `{"t":1}`), doc("sync", `{"enabled":false}`),
		row("config_local", fieldz{"key": "accounts/home", "patch": `{"config_dir":"/home/somebody/.claude-home"}`, "updated_at": at}),
		row("config_local", fieldz{"key": "policy", "patch": `{"serve":{"max_builders":4},"label":"here"}`, "updated_at": at}),
		row("config_write_stamp", fieldz{"key": "candidates/sonnet", "stamp": "117000000000000000"}),
		row("config_write_stamp", fieldz{"key": "candidates/removed", "stamp": "117000000000000001"}),
		row("config_write_stamp", fieldz{"key": "gates/anthropic@work", "stamp": "117000000000000002"}),
		row("config_write_stamp", fieldz{"key": "gates/openai", "stamp": "117000000000000003"}),
		row("config_write_stamp", fieldz{"key": "consent/" + gitURL, "stamp": "117000000000000004"}),
		row("config_write_stamp", fieldz{"key": "consent/https://example.com/forgotten.git", "stamp": "117000000000000006"}),
		row("config_write_stamp", fieldz{"key": "hooks", "stamp": "117000000000000005"}),
		row("shared_applied", fieldz{"doc": "config", "key": "candidates/sonnet", "origin": oldfixture.Other, "stamp": "117000000000000009"}),
		row("shared_applied", fieldz{"doc": "secrets", "key": "x", "origin": oldfixture.Other, "stamp": "5"}),
		row("config_import", fieldz{"id": 4, "name": "policy", "source_path": "/c/policy.json", "body": []byte("{\xff}"), "imported_at": at}),
		row("secret", fieldz{"name": "sync.key", "value": []byte("gone"), "updated_at": at}),
		row("session_consent", fieldz{"harness_kind": "claude", "session_id": "s-1", "answer": "yes", "answer_at": at, "told": "once", "told_at": at}),
		row("config_local", fieldz{"key": "hooks", "patch": `{"a":1}`, "updated_at": at}),
		kv("live/rec-moved", `{"progress":{"clocks":{}}}`), kv("daemon", `{"pid":1}`), kv("claim/full", `"c"`), kv("wait/full", `"w"`), kv("opencode-active:x", `1`), kv("planner/mm-1", `{"old":1}`),
		kv("mastermind/mm-1", `{"new":1}`), kv("planner/mm-9", `{"only":1}`), kv("hooks.log", `[]`), kv("board.themes.seeded.v1", `"seeded"`), kv("ui", `{}`), kv("ingested.archive.1", `1`),
		kv("sync.hybrid_clock.v1", `"117000000000000007"`), kv("sync.agenthash.v1", `{"a":"b"}`), kv("sync.filehash.v1", `{"c":"d"}`),
		kv("live/rec-full", `{"stream_offset":99,"remote_status":"","viewed_at":"2026-10-01T10:00:00Z","clocks":{"sampled_at":"2026-10-12T09:00:00Z","cpu_ticks":80},"newer":true}`),
		kv("live/rec-nobody", `{"stream_offset":1}`),
		kv("ledger", jsonText(t, fieldz{"entries": []any{limit("rate_limited", "out of room in "+workDir+" with "+aSecret), limit("spawn_failed", "cannot start in "+workDir),
			limit("rate_limited", "again"), fieldz{"kind": "rate_limited", "subject": "google", "at": later(0)}}})),
		kv("serve.ledger", jsonText(t, fieldz{"entries": []any{limit("rate_limited", "the server's")}})),
		kv("availability", `{"events":[{"at":"2026-10-01T09:00:00Z","kind":"cleared","provider":"openai","source":"person"}]}`),
		kv("latency", `{"samples":[{"at":"2026-10-01T09:00:00Z","token":"gpt","host":"zen","ttft_ms":1,"total_ms":2},{"at":"2026-10-01T08:00:00Z","token":"gpt","host":"zen","ttft_ms":3,"total_ms":4}]}`),
	}
	return rows
}

func TestConvertEverything(t *testing.T) {
	_, rep := mustConvert(t, fixture(t, everything(t)))
	var out strings.Builder
	if err := rep.Write(&out); err != nil {
		t.Fatal(err)
	}
	t.Log(out.String())
	want := map[string]int{changeSameName: 2, changeName: 1, changeNoTime: 7, changeNumber: 5, changeLocal: 2, changeHash: 10, changeSameFile: 2,
		changeClash: 4, changeNote: 2, changeMerged: 2, changeText: 2, changeFiner: 1}
	if !maps.Equal(rep.Changed, want) {
		t.Errorf("changed on the way: %v, want %v", rep.Changed, want)
	}
}

// A chain's row can be gone while the names of its members are still there.
func TestMembersOfAChainThatIsNotThereAreCountedAndLeftOut(t *testing.T) {
	spec := everything(t)
	spec.Shared = append(spec.Shared, row("chain_member", fieldz{"chain_id": "gone", "binding": "full", "actor": "builder", "seq": 0}),
		row("chain_member", fieldz{"chain_id": "gone", "binding": "nobody", "actor": "reviewer", "seq": 1}))
	dir, rep := mustConvert(t, fixture(t, spec))
	if got := rep.Dropped[dropMember]; got != 2 {
		t.Errorf("%d members were counted as dropped, want 2", got)
	}
	pool, err := db.OpenRaw(db.SharedPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	left, err := query(t.Context(), pool, `SELECT chain_id, binding FROM chain_member`)
	if err != nil || len(left) != 1 || left[0].text("chain_id") != "ch-1" {
		t.Errorf("the members are %v, %v, want the one of ch-1", left, err)
	}
}
