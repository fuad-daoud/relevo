package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// requireNoMachineField fails when a shared row or a history line holds a name of
// something on this machine.
func requireNoMachineField(t *testing.T, s *Store) {
	t.Helper()
	for key, row := range settingRows(t, s) {
		for _, word := range []string{"config_dir", `"home"`, "serve"} {
			if strings.Contains(string(row.Value), word) {
				t.Errorf("shared row %s = %s, want no %s in it", key, row.Value, word)
			}
		}
	}
	revs, err := s.Log(0)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	for _, r := range revs {
		full, err := s.Revision(r.Rev)
		if err != nil {
			t.Fatalf("Revision: %v", err)
		}
		for _, word := range []string{"config_dir", `"home"`, "serve"} {
			if strings.Contains(string(full.Changes)+string(full.Snapshot), word) {
				t.Errorf("history line %d holds %s: %s", r.Rev, word, full.Changes)
			}
		}
	}
}

const (
	servingPolicy = `{"max_switches":2,"serve":{"max_builders":3}}`
	claudeAccount = `[{"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/mine"}]`
	codexAccount  = `[{"name":"work","harness":"codex","groups":["openai"],"home":"/codex"}]`

	opencodeAccount = `[{"name":"work","harness":"opencode","groups":["openai"],"integration":"i","label":"l"}]`
)

func TestAnImportKeepsMachineFieldsHere(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	importFile(t, s, "policy.json", servingPolicy)

	requireNoMachineField(t, s)
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, rm(servingPolicy)) {
		t.Errorf("policy = %s, %v, want what the file said", body, err)
	}
}

// TestARollbackKeepsMachineFieldsHere rolls back to a document that still holds the
// fields: they fill this machine's layer where it says nothing, never the shared
// rows, and never over what this machine says now.
func TestARollbackKeepsMachineFieldsHere(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	seedSharedDoc(t, s, map[Section]string{Policy: servingPolicy, Accounts: claudeAccount})
	mustPut(t, s, Prices, docPrices)
	revs, err := s.Log(0)
	if err != nil || len(revs) != 2 {
		t.Fatalf("Log = %v, %v, want the baseline and one line", revs, err)
	}
	baseline := revs[1].Rev

	mustPut(t, s, Policy, `{"max_switches":5,"serve":{"max_builders":9}}`)
	if err := s.Delete(Accounts); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Rollback(baseline); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	for key, row := range settingRows(t, s) {
		if strings.Contains(string(row.Value), "serve") || strings.Contains(string(row.Value), "config_dir") {
			t.Errorf("shared row %s = %s, want no machine field", key, row.Value)
		}
	}
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, rm(`{"max_switches":2,"serve":{"max_builders":9}}`)) {
		t.Errorf("policy = %s, %v, want the old value under this machine's own serve block", body, err)
	}
	if body, _, err := s.Body(Accounts); err != nil || !sameValue(body, rm(claudeAccount)) {
		t.Errorf("accounts = %s, %v, want the account with its directory", body, err)
	}
}

// TestARollbackOverAnAccountIsJudgedWithItsDirectory pins that the directory only
// this machine knows counts when the old document is checked: without it every
// rollback of a machine with such an account would be refused.
func TestARollbackOverAnAccountIsJudgedWithItsDirectory(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	mustPut(t, s, Servers, docServers)
	if _, err := s.Rollback(1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, ok, err := s.Body(Servers); err != nil || ok {
		t.Errorf("servers after the rollback: present %v, %v, want them gone", ok, err)
	}
}

func TestARefusedRollbackWritesNothing(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	mustPut(t, s, Servers, docServers)
	if err := s.db.Tx(func(t *db.Tx) error {
		return t.SettingLocalPut("accounts/work", []byte(`{"config_dir":7}`), s.now())
	}); err != nil {
		t.Fatal(err)
	}
	before, lines := settingRows(t, s), historyLen(t, s)
	if _, err := s.Rollback(1); err == nil || !strings.Contains(err.Error(), "rollback to #1") {
		t.Fatalf("Rollback to an account with a broken directory = %v, want a refusal naming the revision", err)
	}
	requireChanged(t, before, settingRows(t, s))
	if got := historyLen(t, s); got != lines {
		t.Errorf("history grew by %d lines", got-lines)
	}
}

// TestAnOverrideStaysOnThisMachine pins that an edit of one shared field neither
// hands this machine's other overrides to everyone nor drops them.
func TestAnOverrideStaysOnThisMachine(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Policy, servingPolicy)
	if err := s.PutLocal(Doc{Policy: rm(`{"max_switches":7,"order":{"builder":["mine"]},"serve":{"max_builders":3}}`)}); err != nil {
		t.Fatalf("PutLocal: %v", err)
	}
	read, _, err := s.Body(Policy)
	if err != nil {
		t.Fatal(err)
	}
	updated := decodeObject(read)
	updated["serve"] = rm(`{"max_builders":4}`)
	updated["stall_after_ms"] = rm(`1200000`)
	mustPut(t, s, Policy, string(mustJSON(updated)))

	requireNoMachineField(t, s)
	row := string(settingRows(t, s)["policy"].Value)
	if strings.Contains(row, "mine") || strings.Contains(row, "order") || !strings.Contains(row, `"max_switches":2`) || !strings.Contains(row, "stall_after_ms") {
		t.Errorf("shared policy = %s, want no value of an override and no trace of its field", row)
	}
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, mustJSON(updated)) {
		t.Errorf("policy here = %s, %v, want %s", body, err, mustJSON(updated))
	}
}

// TestAWriteOfOneMachineFieldKeepsTheOthers pins the local row of an account whose
// harness changes: its old field is cleared without taking the new one along.
func TestAWriteOfOneMachineFieldKeepsTheOthers(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	const codex = `[{"name":"work","harness":"codex","groups":["openai"],"home":"/codex"}]`
	mustPut(t, s, Accounts, codex)
	if body, _, err := s.Body(Accounts); err != nil || !sameValue(body, rm(codex)) {
		t.Errorf("accounts = %s, %v, want %s", body, err, codex)
	}
}

// TestDeletingAnAbsentSectionIsNoError pins it for the sections with machine
// fields, whose body a delete must not need.
func TestDeletingAnAbsentSectionIsNoError(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	for _, sec := range []Section{Policy, Accounts, Servers} {
		if err := s.Delete(sec); err != nil {
			t.Errorf("Delete(%s) = %v, want nil", sec, err)
		}
	}
	if got := historyLen(t, s); got != 0 {
		t.Errorf("history = %d lines, want none", got)
	}
}

func TestCarryMakesOnlyTheWritersChange(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ read, written, current, want string }{
		"nothing written":              {`{"a":1}`, `{"a":1}`, `{"a":2}`, `{"a":2}`},
		"nothing else changed":         {`{"a":1}`, `{"a":2}`, `{"a":1}`, `{"a":2}`},
		"two fields":                   {`{"a":1,"b":1}`, `{"a":2,"b":1}`, `{"a":1,"b":2}`, `{"a":2,"b":2}`},
		"one field, the writer's":      {`{"a":1}`, `{"a":2}`, `{"a":3}`, `{"a":2}`},
		"nested fields":                {`{"x":{"a":1,"b":1}}`, `{"x":{"a":2,"b":1}}`, `{"x":{"a":1,"b":2}}`, `{"x":{"a":2,"b":2}}`},
		"a field gone meanwhile":       {`{"a":1,"x":{"y":1}}`, `{"a":2,"x":{"y":1}}`, `{"a":1}`, `{"a":2}`},
		"a field the writer removed":   {`{"a":1,"b":1}`, `{"b":1}`, `{"a":1,"b":2}`, `{"b":2}`},
		"a field added meanwhile":      {`{"a":1}`, `{"a":2}`, `{"a":1,"c":3}`, `{"a":2,"c":3}`},
		"a list is not merged":         {`{"l":[1]}`, `{"l":[1,2]}`, `{"l":[1,3]}`, `{"l":[1,2]}`},
		"a field set to nothing in it": {`{"a":5,"b":1}`, `{"a":{},"b":1}`, `{"a":5,"b":2}`, `{"a":{},"b":2}`},
		"an item gone and untouched":   {`{"a":1}`, `{"a":1}`, ``, ``},
		"an item gone but edited":      {`{"a":1}`, `{"a":2}`, ``, `{"a":2}`},
		"an item edited but removed":   {`{"a":1}`, ``, `{"a":2}`, ``},
	} {
		raw := func(s string) json.RawMessage {
			if s == "" {
				return nil
			}
			return rm(s)
		}
		got := carry(raw(tc.read), raw(tc.written), raw(tc.current))
		if (got == nil) != (tc.want == "") || !sameValue(got, raw(tc.want)) {
			t.Errorf("%s: carry = %s, want %s", name, got, tc.want)
		}
	}
}

// TestAnEditOverAChangedSectionKeepsBoth covers what meets an edit made of an older
// reading, on each path that takes one.
func TestAnEditOverAChangedSectionKeepsBoth(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Policy, `{"max_switches":1}`)
	mustPut(t, s, Servers, heldServers)
	read, err := s.mergedDoc()
	if err != nil {
		t.Fatal(err)
	}
	stale := s.EditOf(read)

	// Meanwhile another field is set, and a section the editor leaves alone goes.
	mustPut(t, s, Policy, `{"max_switches":1,"order":{"builder":["b"]}}`)
	if err := s.Delete(Servers); err != nil {
		t.Fatal(err)
	}
	doc := copyDoc(read)
	doc[Policy] = rm(`{"max_switches":2}`)
	if _, err := stale.PutDoc(doc); err != nil {
		t.Fatalf("PutDoc: %v", err)
	}
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, rm(`{"max_switches":2,"order":{"builder":["b"]}}`)) {
		t.Errorf("policy = %s, %v, want both edits", body, err)
	}
	if _, ok, err := s.Body(Servers); err != nil || ok {
		t.Errorf("servers: present %v, %v, want the removal to stand", ok, err)
	}
	mustPut(t, stale, Servers, heldServers)
	if _, ok, err := s.Body(Servers); err != nil || ok {
		t.Errorf("servers after an unchanged write: present %v, %v, want the removal to stand", ok, err)
	}

	if err := stale.PutLocal(Doc{Policy: rm(`{"max_switches":3}`)}); err != nil {
		t.Fatalf("PutLocal: %v", err)
	}
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, rm(`{"max_switches":3,"order":{"builder":["b"]}}`)) {
		t.Errorf("policy here = %s, %v, want the override over the section as it is now", body, err)
	}
}

// TestAnImportNamesItsCandidates pins that a file which leaves names out can be
// stored at all: an item's row is found by its name.
func TestAnImportNamesItsCandidates(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	importFile(t, s, "candidates.json", `[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`)
	requireOrder(t, s, Candidates, "sonnet")
	if got := historyLen(t, s); got != 1 {
		t.Errorf("history = %d lines, want the import's one", got)
	}
}

// TestARollbackNamesTheCandidatesOfAnOldDocument pins it for a revision from before
// every candidate had a name.
func TestARollbackNamesTheCandidatesOfAnOldDocument(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	const old = `{"candidates":[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]}`
	var rev int64
	if err := s.db.Tx(func(t *db.Tx) error {
		var err error
		rev, err = t.SettingRevisionAdd(db.RevisionRow{At: revAt, Source: "cli", Changes: []byte("[]"), Snapshot: []byte(old)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, Candidates, listOf(candidateNamed("other", "one")))
	if _, err := s.Rollback(rev); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	requireOrder(t, s, Candidates, "sonnet")
}

// TestACarriedValueKeepsItsText pins that a command survives a merge as it was
// written.
func TestACarriedValueKeepsItsText(t *testing.T) {
	t.Parallel()
	const want = `{"gate":"a && b > c","name":"x"}`
	if got := carry(rm(`{}`), rm(`{"gate":"a && b > c"}`), rm(`{"name":"x"}`)); string(got) != want {
		t.Errorf("carry = %s, want %s", got, want)
	}
}

// TestAnEditKeepsTheOrderAnotherCommandGave pins that a list comes back in the order
// it has now, not in the one its writer read, unless the writer changed the order.
func TestAnEditKeepsTheOrderAnotherCommandGave(t *testing.T) {
	t.Parallel()
	a, b, c := candidateNamed("a", "one"), candidateNamed("b", "one"), candidateNamed("c", "one")
	b2, n, o := candidateNamed("b", "two"), candidateNamed("n", "one"), candidateNamed("o", "one")
	for name, tc := range map[string]struct {
		now, written []string
		want         []string
	}{
		"an edit over a new order":              {[]string{c, b, a}, []string{a, b2, c}, []string{"c", "b", "a"}},
		"an edit over a new first item":         {[]string{n, a, b, c}, []string{a, b2, c}, []string{"n", "a", "b", "c"}},
		"a new item over a new order":           {[]string{c, b, a}, []string{a, b, n, c}, []string{"c", "b", "n", "a"}},
		"a new first item over a new order":     {[]string{c, b, a}, []string{n, a, b, c}, []string{"n", "c", "b", "a"}},
		"a new last item beside another":        {[]string{a, b, c, o}, []string{a, b, c, n}, []string{"a", "b", "c", "o", "n"}},
		"a new item after one that is gone":     {[]string{a, c}, []string{a, b, n, c}, []string{"a", "n", "c"}},
		"a removal over a new order":            {[]string{c, b, a}, []string{a, c}, []string{"c", "a"}},
		"an order of the writer's own":          {[]string{a, b2, c}, []string{c, a, b}, []string{"c", "a", "b"}},
		"that order over another":               {[]string{b, a, c}, []string{c, a, b}, []string{"c", "a", "b"}},
		"that order over a new first item":      {[]string{n, a, b, c}, []string{c, a, b}, []string{"n", "c", "a", "b"}},
		"a move of one that is gone":            {[]string{c, a}, []string{a, c, b}, []string{"c", "a"}},
		"an edited item that is gone meanwhile": {[]string{c, a}, []string{a, b2, c}, []string{"c", "a", "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t).As("cli", "edit")
			mustPut(t, s, Candidates, listOf(a, b, c))
			read, err := s.mergedDoc()
			if err != nil {
				t.Fatal(err)
			}
			mustPut(t, s, Candidates, listOf(tc.now...))
			mustPut(t, s.EditOf(read), Candidates, listOf(tc.written...))
			requireOrder(t, s, Candidates, tc.want...)
		})
	}
}

// TestAnUntouchedListIsNotWritten pins what an editor left open does to a section it
// only carried along: the order of the accounts says which is used first, and saving
// another section must neither put the old one back nor say in the history that it did.
func TestAnUntouchedListIsNotWritten(t *testing.T) {
	t.Parallel()
	account := func(name string) string {
		return `{"name":"` + name + `","harness":"claude","groups":["anthropic"],"config_dir":"/` + name + `"}`
	}
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Policy, `{"max_switches":1}`)
	mustPut(t, s, Accounts, listOf(account("work"), account("home")))
	read, err := s.mergedDoc()
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, Accounts, listOf(account("new"), account("home"), account("work")))
	before, lines := settingRows(t, s), historyLen(t, s)

	doc := copyDoc(read)
	doc[Policy] = rm(`{"max_switches":2}`)
	if _, err := s.EditOf(read).PutDoc(doc); err != nil {
		t.Fatalf("PutDoc: %v", err)
	}
	requireChanged(t, before, settingRows(t, s), "policy")
	requireOrder(t, s, Accounts, "new", "home", "work")
	revs, err := s.Log(1)
	if err != nil || historyLen(t, s) != lines+1 {
		t.Fatalf("Log = %v, %v, want one more line", revs, err)
	}
	if changes := revChanges(t, revs[0]); len(changes) != 1 || changes[0].Path != "policy.max_switches" {
		t.Errorf("changes = %+v, want the policy's alone", changes)
	}
}

// TestAMachineFieldInAnotherLetterCaseStaysHere pins that the fields are found as the
// decoder of the section finds them, on each way into the shared rows and out of the
// local ones.
func TestAMachineFieldInAnotherLetterCaseStaysHere(t *testing.T) {
	t.Parallel()
	const account = `[{"name":"work","harness":"claude","groups":["anthropic"],"Config_Dir":"/mine"}]`
	dir := func(s *Store) string {
		L, err := s.Load()
		if err != nil || len(L.Accounts) != 1 {
			t.Fatalf("Load = %+v, %v, want one account", L.Accounts, err)
		}
		return L.Accounts[0].ConfigDir
	}
	requireClean := func(s *Store) {
		t.Helper()
		for key, row := range settingRows(t, s) {
			if text := strings.ToLower(string(row.Value)); strings.Contains(text, "config_dir") || strings.Contains(text, "serve") {
				t.Errorf("shared row %s = %s, want no machine field", key, row.Value)
			}
		}
	}

	s := openBoundStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, account)
	mustPut(t, s, Policy, `{"max_switches":2,"Serve":{"max_builders":3}}`)
	requireClean(s)
	if got := dir(s); got != "/mine" {
		t.Errorf("config_dir = %q, want /mine", got)
	}
	if L, err := s.Load(); err != nil || L.Policy.Serve == nil {
		t.Errorf("Load = %+v, %v, want the serve block", L.Policy, err)
	}
	if err := arrive(s.Doc(), "accounts/work", rm(`{"name":"work","harness":"claude","groups":["anthropic"],"CONFIG_DIR":"/theirs"}`)); err != nil {
		t.Fatalf("arrive: %v", err)
	}
	requireClean(s)
	if got := dir(s); got != "/mine" {
		t.Errorf("config_dir after an arrival = %q, want this machine's", got)
	}

	// Of two spellings the one the decoder uses stands.
	mustPut(t, s, Accounts, `[{"name":"work","harness":"claude","groups":["anthropic"],"Config_Dir":"/other","config_dir":"/both"}]`)
	if got := dir(s); got != "/both" {
		t.Errorf("config_dir of two = %q, want /both", got)
	}

	// An override is found again by the write that clears it.
	if err := s.PutLocal(Doc{Policy: rm(`{"max_switches":2,"SERVE":{"max_builders":4}}`)}); err != nil {
		t.Fatalf("PutLocal: %v", err)
	}
	mustPut(t, s, Policy, `{"max_switches":2}`)
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, rm(`{"max_switches":2}`)) {
		t.Errorf("policy = %s, %v, want the serve block gone", body, err)
	}
}

// TestARollbackBringsBackARemovedAccount pins that the directory outlives the account
// here, the one place that knows it, and that an account added under the same name
// starts without it, also when the whole section went.
func TestARollbackBringsBackARemovedAccount(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	mustPut(t, s, Accounts, `[]`)
	if _, err := s.Rollback(1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if body, _, err := s.Body(Accounts); err != nil || !sameValue(body, rm(claudeAccount)) {
		t.Errorf("accounts = %s, %v, want the account with its directory", body, err)
	}

	mustPut(t, s, Accounts, `[]`)
	if _, err := s.Put(Accounts, []byte(`[{"name":"work","harness":"claude","groups":["anthropic"]}]`)); err == nil {
		t.Error("an account added without a directory took the removed one's")
	}
	const codex = `[{"name":"work","harness":"codex","groups":["openai"],"home":"/codex"}]`
	mustPut(t, s, Accounts, codex)
	requireAccounts(t, s, codex)

	if err := s.Delete(Accounts); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Put(Accounts, []byte(`[{"name":"work","harness":"codex","groups":["openai"]}]`)); err == nil {
		t.Error("an account added after the section went took the removed one's home")
	}
	mustPut(t, s, Accounts, opencodeAccount)
	requireAccounts(t, s, opencodeAccount)
}

func requireAccounts(t *testing.T, s *Store, want string) {
	t.Helper()
	if body, _, err := s.Body(Accounts); err != nil || !sameValue(body, rm(want)) {
		t.Errorf("accounts = %s, %v, want %s", body, err, want)
	}
	if _, err := s.Load(); err != nil {
		t.Errorf("Load: %v", err)
	}
}

// TestARollbackIsNotHeldUpByALaterAccountOfTheName pins that the directory of a
// removed account does not refuse the one of another harness that had the name first.
func TestARollbackIsNotHeldUpByALaterAccountOfTheName(t *testing.T) {
	t.Parallel()
	for harness, later := range map[string]string{"claude": claudeAccount, "codex": codexAccount} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			s := openStore(t).As("cli", "edit")
			mustPut(t, s, Accounts, opencodeAccount)
			mustPut(t, s, Accounts, `[]`)
			mustPut(t, s, Accounts, later)
			mustPut(t, s, Accounts, `[]`)
			if _, err := s.Rollback(1); err != nil {
				t.Fatalf("Rollback: %v", err)
			}
			requireAccounts(t, s, opencodeAccount)
		})
	}
}

// TestARollbackDropsOnlyTheFieldInTheWay pins that the home an old document brings
// back is not lost with the stale directory beside it.
func TestARollbackDropsOnlyTheFieldInTheWay(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	seedSharedDoc(t, s, map[Section]string{Accounts: codexAccount})
	mustPut(t, s, Prices, docPrices)
	revs, err := s.Log(0)
	if err != nil || len(revs) != 2 {
		t.Fatalf("Log = %v, %v, want the baseline and one line", revs, err)
	}
	if err := s.Delete(Accounts); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustPut(t, s, Accounts, claudeAccount)
	mustPut(t, s, Accounts, `[]`)
	if _, err := s.Rollback(revs[1].Rev); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	requireAccounts(t, s, codexAccount)
}

// TestAnArrivalIsNotHeldUpByARemovedAccount pins the same for an item of a peer, and
// that one refused for another reason leaves the directory where it was.
func TestAnArrivalIsNotHeldUpByARemovedAccount(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(*Store) error{
		"the account removed": func(s *Store) error { _, err := s.Put(Accounts, []byte(`[]`)); return err },
		"the section removed": func(s *Store) error { return s.Delete(Accounts) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t).As("cli", "edit")
			mustPut(t, s, Accounts, claudeAccount)
			if err := remove(s); err != nil {
				t.Fatalf("remove: %v", err)
			}
			refused := rm(`{"name":"work","harness":"opencode","groups":["openai"]}`)
			if err := arrive(s.Doc(), "accounts/work", refused); err == nil {
				t.Fatal("an opencode account with no login arrived")
			}
			requireDirectoryKept(t, s)
			item := rm(opencodeAccount[1 : len(opencodeAccount)-1])
			if err := arrive(s.Doc(), "accounts/work", item); err != nil {
				t.Fatalf("arrive: %v", err)
			}
			requireAccounts(t, s, opencodeAccount)
		})
	}
}

// requireDirectoryKept fails unless the local row of claudeAccount is as it was written.
func requireDirectoryKept(t *testing.T, s *Store) {
	t.Helper()
	local, _, err := s.db.SettingLocalGet("accounts/work")
	if err != nil || !sameValue(local, rm(`{"config_dir":"/mine"}`)) {
		t.Errorf("local row = %s, %v, want the directory alone", local, err)
	}
}

// TestAnArrivalFindsTheDirectoryOfItsAccount pins that an account removed and sent
// again is complete here: the directory goes only when it is in the way.
func TestAnArrivalFindsTheDirectoryOfItsAccount(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	mustPut(t, s, Accounts, `[]`)
	if err := arrive(s.Doc(), "accounts/work", rm(`{"name":"work","harness":"claude","groups":["anthropic"]}`)); err != nil {
		t.Fatalf("arrive: %v", err)
	}
	requireAccounts(t, s, claudeAccount)
	requireDirectoryKept(t, s)
}

// TestARollbackLeavesABrokenSection pins that rows no write would leave, which refuse
// every Load, are still rolled back out of.
func TestARollbackLeavesABrokenSection(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	if err := s.db.Tx(func(t *db.Tx) error {
		return putRaw(t, Accounts, []byte(`[{"harness":"claude"}]`))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil {
		t.Fatal("Load took an account with no name")
	}
	if _, err := s.Rollback(1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	requireAccounts(t, s, claudeAccount)
}

// TestAnAccountOfAnotherHarnessArrivesOverOneInUse pins that the item lands as it came and
// that this machine's directory of the old harness goes, and is told: refusing the item for
// something only this machine knows would leave it with other settings than everyone else.
func TestAnAccountOfAnotherHarnessArrivesOverOneInUse(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Accounts, claudeAccount)
	if err := arrive(s.Doc(), "accounts/work", rm(opencodeAccount[1:len(opencodeAccount)-1])); err != nil {
		t.Fatalf("arrive: %v", err)
	}
	requireAccounts(t, s, opencodeAccount)
	if patch, ok, err := s.db.SettingLocalGet("accounts/work"); err != nil || ok {
		t.Errorf("this machine's layer still says %s, %v", patch, err)
	}
	revs, err := s.Log(1)
	if err != nil || len(revs) != 1 || !strings.Contains(revs[0].Message, "config_dir of accounts/work") {
		t.Errorf("last revision = %+v, %v, want it to name the dropped directory", revs, err)
	}
}
