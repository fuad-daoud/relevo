package config

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

const (
	sharedAccount = `{"name":"work","harness":"claude","groups":["anthropic"]}`
	execAgent     = `{"shape":"writer","native":{"claude":{"agent":"my-exec"}}}`
	execActor     = `{"agent":"my-exec","candidates":["m"]}`
	oneCandidate  = `{"name":"m","harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}`
)

// mustArrive applies items in the order they are given, key then value, "" for a removal.
func mustArrive(t *testing.T, s *Store, items ...[2]string) {
	t.Helper()
	for _, it := range items {
		var value json.RawMessage
		if it[1] != "" {
			value = json.RawMessage(it[1])
		}
		if err := arrive(s.Doc(), it[0], value); err != nil {
			t.Fatalf("arrive %s: %v", it[0], err)
		}
	}
}

func mustLoad(t *testing.T, s *Store) Loaded {
	t.Helper()
	L, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return L
}

func warned(L Loaded, text string) bool {
	return slices.ContainsFunc(L.Warnings, func(w string) bool { return strings.Contains(w, text) })
}

// TestItemsThatNeedEachOtherLandInAnyOrder pins that an actor is stored before its agent
// is, and that the reader leaves it out until it fits: a refusal would depend on what came
// first, and the machines would end with different rows.
func TestItemsThatNeedEachOtherLandInAnyOrder(t *testing.T) {
	t.Parallel()
	items := [][2]string{{"actors/mine", execActor}, {"agents/my-exec", execAgent}, {"candidates/m", oneCandidate}, {"order/candidates", `["m"]`}}
	one, other := openBoundStore(t), openBoundStore(t)
	mustArrive(t, one, items[0])
	if L := mustLoad(t, one); len(L.Actors) != 0 || !warned(L, "actors/mine is not used") {
		t.Errorf("before its agent the actor is %v with warnings %v", L.Actors, L.Warnings)
	}
	mustArrive(t, one, items[1:]...)
	backward := slices.Clone(items)
	slices.Reverse(backward)
	mustArrive(t, other, backward...)
	if a, b := mustCurrent(t, one), mustCurrent(t, other); a != b {
		t.Errorf("one order gives %s and the other %s", a, b)
	}
	if L := mustLoad(t, one); len(L.Actors) != 1 || warned(L, "is not used") {
		t.Errorf("with its agent the actor is %v with warnings %v", L.Actors, L.Warnings)
	}
}

// TestOnlyWhatIsLeftAloneMayGoOnNotFitting pins what a write here may do beside an item that
// does not fit: everything but leave a new one behind.
func TestOnlyWhatIsLeftAloneMayGoOnNotFitting(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t).As("config set", "")
	mustArrive(t, s, [2]string{"candidates/m", oneCandidate}, [2]string{"agents/my-exec", execAgent}, [2]string{"actors/mine", execActor}, [2]string{"agents/my-exec", ""})
	if L := mustLoad(t, s); len(L.Actors) != 0 || !warned(L, "actors/mine is not used") {
		t.Fatalf("without its agent the actor is %v with warnings %v", L.Actors, L.Warnings)
	}

	mustPut(t, s, Servers, docServers)
	mustPut(t, s, Actors, `{"mine":`+execActor+`,"more":{"agent":"plan-executor","candidates":["m"]}}`)
	if L := mustLoad(t, s); len(L.Actors) != 1 {
		t.Errorf("actors = %v, want the new one alone", L.Actors)
	}
	if _, err := s.PutDoc(Doc{Policy: rm(`{"max_switches":3}`)}); err != nil {
		t.Errorf("PutDoc: %v", err)
	}
	if err := s.PutLocal(Doc{Policy: rm(`{"max_switches":4}`)}); err != nil {
		t.Errorf("PutLocal: %v", err)
	}
	if err := s.Delete(Servers); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if _, err := s.Rollback(5); err != nil {
		t.Errorf("Rollback: %v", err)
	}
	for _, body := range []string{
		`{"mine":{"agent":"my-exec","candidates":["m"],"tier":"yolo"}}`,
		`{"mine":` + execActor + `,"new":{"agent":"my-exec","candidates":["m"]}}`,
	} {
		if _, err := s.Put(Actors, []byte(body)); !errors.Is(err, ErrInvalidValue) {
			t.Errorf("Put of %s = %v, want a refusal", body, err)
		}
	}
	mustPut(t, s, Actors, `{}`)
}

// TestAnAccountWaitsForItsDirectoryHere pins an account of another machine: stored, told and
// not used until this machine gives it a directory, and in the way of no other write.
func TestAnAccountWaitsForItsDirectoryHere(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t).As("config set", "")
	mustPut(t, s, Candidates, docCandidates)
	mustArrive(t, s, [2]string{"accounts/work", sharedAccount})
	if L := mustLoad(t, s); len(L.Accounts) != 0 || !warned(L, "accounts/work is not used: it has no directory on this machine; give it one here to use it") {
		t.Errorf("accounts = %v with warnings %v", L.Accounts, L.Warnings)
	}
	mustPut(t, s, Policy, `{"max_switches":3}`)
	if _, err := s.Rollback(1); err != nil {
		t.Errorf("Rollback beside it: %v", err)
	}
	mustArrive(t, s, [2]string{"accounts/work", sharedAccount})
	if _, err := s.Put(Accounts, []byte(`[`+sharedAccount+`,{"name":"home","harness":"claude","groups":["anthropic"]}]`)); err == nil {
		t.Error("a new account without a directory was taken")
	}
	mustPut(t, s, Accounts, claudeAccount)
	if L := mustLoad(t, s); len(L.Accounts) != 1 || warned(L, "is not used") {
		t.Errorf("with its directory: accounts = %v, warnings %v", L.Accounts, L.Warnings)
	}
}

// TestALocalFieldInTheWayIsDropped pins that of this machine's own fields only the one that
// does not fit goes.
func TestALocalFieldInTheWayIsDropped(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t)
	mustPut(t, s, Policy, `{"max_switches":2}`)
	if err := s.PutLocal(Doc{Policy: rm(`{"max_switches":4,"serve":{"max_builders":3}}`)}); err != nil {
		t.Fatalf("PutLocal: %v", err)
	}
	if err := s.db.Tx(func(tx *db.Tx) error {
		return tx.SettingLocalPut("policy", []byte(`{"max_switches":"many","serve":{"max_builders":3}}`), s.now())
	}); err != nil {
		t.Fatal(err)
	}
	mustArrive(t, s, [2]string{"policy", `{"max_switches":5}`})
	if body, _, err := s.Body(Policy); err != nil || !sameValue(body, rm(`{"max_switches":5,"serve":{"max_builders":3}}`)) {
		t.Errorf("policy = %s, %v", body, err)
	}
	revs, err := s.Log(1)
	if err != nil || !strings.Contains(revs[0].Message, "this machine's own max_switches of policy") {
		t.Errorf("the revision says %q, %v", revs[0].Message, err)
	}
}

// TestAnArrivingOrderIsTheLists pins the order of a list as an item: it may come before the
// items it names, and what is no order is refused.
func TestAnArrivingOrderIsTheLists(t *testing.T) {
	t.Parallel()
	named := func(name string) string { return strings.Replace(oneCandidate, `"m"`, `"`+name+`"`, 1) }
	s := openBoundStore(t)
	mustArrive(t, s, [2]string{"order/candidates", `["c","a","b"]`}, [2]string{"candidates/a", named("a")},
		[2]string{"candidates/b", named("b")}, [2]string{"candidates/c", named("c")})
	order := func() string {
		body, _, err := s.Body(Candidates)
		if err != nil {
			t.Fatal(err)
		}
		items, err := splits(Candidates, body)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.name)
		}
		return strings.Join(out, " ")
	}
	if got := order(); got != "c a b" {
		t.Errorf("the candidates are %s, want c a b", got)
	}
	mustArrive(t, s, [2]string{"order/candidates", `["b","c"]`})
	if got := order(); got != "b c a" {
		t.Errorf("the candidates are %s, want b c a", got)
	}
	for key, value := range map[string]string{"order/candidates": `{"a":1}`, "order/policy": `["a"]`, "order/nothing": `[]`} {
		if err := arrive(s.Doc(), key, rm(value)); !errors.Is(err, ErrInvalidValue) {
			t.Errorf("%s of %s = %v, want a refusal", key, value, err)
		}
	}
}

// TestALostValueIsKeptAsItCame pins the history line of an edit that is not in force, also
// where it is a removal or no JSON at all.
func TestALostValueIsKeptAsItCame(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	mustPut(t, s, Servers, zenA)
	before := mustCurrent(t, s)
	for value, want := range map[string]string{
		`{ "url":"https://zen:2222" }`: `[{"path":"servers/zen","op":"add","after":{"url":"https://zen:2222"}}]`,
		"":                             `[{"path":"servers/zen","op":"remove"}]`,
		`{"url`:                        `[{"path":"servers/zen","op":"add","after":"{\"url"}]`,
	} {
		var raw json.RawMessage
		if value != "" {
			raw = rm(value)
		}
		var rev int64
		if err := s.db.Tx(func(tx *db.Tx) (err error) {
			rev, err = s.Doc().LoseIn(tx, "servers/zen", raw, "desk", "older")
			return err
		}); err != nil {
			t.Fatalf("LoseIn: %v", err)
		}
		row, err := s.Revision(rev)
		if err != nil || string(row.Changes) != want || row.Source != "sync-superseded:desk" || row.Message != "older" {
			t.Errorf("revision %d of %q = %+v, %v, want %s", rev, value, row, err, want)
		}
	}
	if got := mustCurrent(t, s); got != before {
		t.Errorf("config = %s, want the unchanged %s", got, before)
	}
}

// TestAnAgentIsNotReadBeforeItsFilesAreWritten pins that a write between the arrival of an
// agent and its files takes the files of before for no edit: they would win over what came.
func TestAnAgentIsNotReadBeforeItsFilesAreWritten(t *testing.T) {
	t.Parallel()
	s, applier := agentsStore(t)
	path := writeAgentFile(t, applier, "claude", "n", "old\n")
	s.setAgent(t, arrivingAgent)
	if _, err := s.CaptureAgentFiles(); err != nil {
		t.Fatal(err)
	}
	if refusal, hard := applyOnce(s, "agents/my-agent", `{"shape":"writer","native":{"claude":{"agent":"n"}},"files":{"claude":"bmV3Cg=="}}`); refusal != nil || hard != nil {
		t.Fatalf("apply: %v, %v", refusal, hard)
	}
	if changed, err := s.CaptureAgentFiles(); err != nil || changed {
		t.Errorf("CaptureAgentFiles = %t, %v, want nothing read", changed, err)
	}
	kept, err := s.RenderArrived(nil)
	if err != nil || len(kept) != 0 {
		t.Fatalf("RenderArrived kept %v, %v", kept, err)
	}
	if got := readAgentFile(t, path); got != "new\n" {
		t.Errorf("the file is %q, want the one that arrived", got)
	}
}

// TestAnAgentThatArrivesAgainIsRenderedAgain has the next version of an agent arrive while the
// one before is being rendered. It must stay to be rendered, or its files are of the old one.
func TestAnAgentThatArrivesAgainIsRenderedAgain(t *testing.T) {
	t.Parallel()
	s, _ := agentsStore(t)
	source := func(body string) string {
		return `{"source":"---\nname: my-agent\ndescription: d\nshape: writer\noutput: report\nrequires: []\nkinds: [claude]\n---\n\n` + body + `\n"}`
	}
	comes := func(body string) {
		t.Helper()
		if refusal, hard := applyOnce(s, "agents/my-agent", source(body)); refusal != nil || hard != nil {
			t.Fatalf("apply %s: %v, %v", body, refusal, hard)
		}
	}
	comes("one")
	rendered := 0
	render := func(string) error {
		if rendered++; rendered == 1 {
			comes("two")
		}
		return nil
	}
	for want, call := range []string{"the first", "the second", "the third"} {
		if _, err := s.RenderArrived(render); err != nil {
			t.Fatal(err)
		}
		if want = min(want+1, 2); rendered != want {
			t.Errorf("after %s call it was rendered %d times, want %d", call, rendered, want)
		}
	}
}
