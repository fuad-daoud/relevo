package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// lose keeps a value in the history that is not in force, and returns the revision of it.
func lose(t *testing.T, s *Store, key, value string) (rev int64) {
	t.Helper()
	if err := s.db.Tx(func(tx *db.Tx) (err error) {
		var raw []byte
		if value != "" {
			raw = []byte(value)
		}
		rev, err = s.Doc().LoseIn(tx, key, raw, "desk", "older")
		return err
	}); err != nil {
		t.Fatalf("LoseIn: %v", err)
	}
	return rev
}

// TestRestoreWritesOneItemOfARevision pins where the value comes from: the edit itself in the
// line of one that lost, and the whole document of any other line.
func TestRestoreWritesOneItemOfARevision(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t).As("config set", "")
	mustPut(t, s, Servers, zenA) // revision 1
	mustPut(t, s, Candidates, docCandidates)
	lost := lose(t, s, "servers/zen", `{"url":"https://zen:3333","fingerprint":"sha256:abcd"}`)
	gone := lose(t, s, "servers/zen", "")
	mustPut(t, s, Servers, zenB)

	stamp, _ := stampOf(t, s, "servers/zen")
	for _, step := range []struct {
		rev  int64
		want string
	}{{lost, "3333"}, {1, "1111"}, {gone, ""}} {
		if err := s.Restore("servers/zen", step.rev); err != nil {
			t.Fatalf("Restore of #%d: %v", step.rev, err)
		}
		body, _, err := s.Body(Servers)
		if err != nil || (step.want == "") != !strings.Contains(string(body), "url") || !strings.Contains(string(body), step.want) {
			t.Errorf("after #%d the servers are %s, %v", step.rev, body, err)
		}
		next, _ := stampOf(t, s, "servers/zen")
		if next <= stamp {
			t.Errorf("#%d has the stamp %s, want one after %s", step.rev, next, stamp)
		}
		stamp = next
		if err := s.Restore("servers/zen", step.rev); !errors.Is(err, ErrNoChange) {
			t.Errorf("Restore of #%d again = %v, want ErrNoChange", step.rev, err)
		}
	}
	if body, _, err := s.Body(Candidates); err != nil || !sameValue(body, rm(docCandidates)) {
		t.Errorf("another section changed: %s, %v", body, err)
	}
	revs, err := s.Log(1)
	if err != nil || revs[0].Source != "config restore" || !strings.HasPrefix(revs[0].Message, "servers/zen of #") {
		t.Errorf("the revision is %+v, %v", revs, err)
	}
}

// TestRestoreOfAWholeSectionAndAnOrder covers the two kinds of item that are no item of a
// section.
func TestRestoreOfAWholeSectionAndAnOrder(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t).As("config set", "")
	two := func(first, second string) string {
		return `[` + strings.Replace(oneCandidate, `"m"`, `"`+first+`"`, 1) + `,` + strings.Replace(strings.Replace(oneCandidate, `"m"`, `"`+second+`"`, 1), "sonnet", "opus", 1) + `]`
	}
	order := func(want string) {
		t.Helper()
		if got := string(settingRows(t, s)["order/candidates"].Value); got != want {
			t.Errorf("the order is %s, want %s", got, want)
		}
	}
	mustPut(t, s, Candidates, two("b", "a")) // revision 1
	lost := lose(t, s, "order/candidates", `["a","b"]`)
	order(`["b","a"]`)
	if err := s.Restore("order/candidates", lost); err != nil {
		t.Fatal(err)
	}
	order(`["a","b"]`)
	if err := s.Restore("order/candidates", 1); err != nil {
		t.Fatal(err)
	}
	order(`["b","a"]`)

	mustPut(t, s, Policy, `{"max_switches":3}`)
	if err := s.Restore("policy", 1); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Body(Policy); err != nil || ok {
		t.Errorf("a section the revision does not have is there: %t, %v", ok, err)
	}
	if err := s.Restore("policy", lose(t, s, "policy", `{"max_switches":5}`)); err != nil {
		t.Fatal(err)
	}
	if body, _, err := s.Body(Policy); err != nil || string(body) != `{"max_switches":5}` {
		t.Errorf("policy = %s, %v", body, err)
	}
}

// TestARestoreThatCannotBeIsRefused pins the refusals, none of which writes anything.
func TestARestoreThatCannotBeIsRefused(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t).As("config set", "")
	mustPut(t, s, Candidates, docCandidates)
	mustPut(t, s, Agents, `{"my-exec":`+execAgent+`}`)
	mustPut(t, s, Actors, `{"mine":`+execActor+`}`)
	before, version := mustCurrent(t, s), mustVersion(t, s)
	for name, c := range map[string]struct {
		key  string
		rev  int64
		want error
	}{
		"a key of nothing":             {"weather/x", 1, ErrInvalidValue},
		"a revision there is not":      {"policy", 99, ErrNoRevision},
		"an agent that an actor needs": {"agents/my-exec", 1, ErrInvalidValue},
		"a value that is broken":       {"policy", lose(t, s, "policy", `{"max_switches":[]}`), ErrInvalidValue},
		"an order of no list":          {"order/policy", 1, ErrInvalidValue},
		"an order that is none":        {"order/candidates", lose(t, s, "order/candidates", `7`), ErrInvalidValue},
	} {
		if err := s.Restore(c.key, c.rev); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if got := mustCurrent(t, s); got != before || mustVersion(t, s) != version {
		t.Errorf("config = %s, want the unchanged %s", got, before)
	}
}

// TestARestoredItemKeepsWhatIsThisMachines pins the two halves of an item: the directory of
// an account is not in the history, and the files of an agent are.
func TestARestoredItemKeepsWhatIsThisMachines(t *testing.T) {
	t.Parallel()
	s, applier := agentsStore(t)
	s = s.As("config set", "")
	mustPut(t, s, Candidates, docCandidates)
	mustPut(t, s, Accounts, claudeAccount)
	if err := s.Restore("accounts/work", lose(t, s, "accounts/work", `{"name":"work","harness":"claude","groups":["openai"],"config_dir":"/theirs"}`)); err != nil {
		t.Fatal(err)
	}
	requireAccounts(t, s, strings.Replace(claudeAccount, "anthropic", "openai", 1))
	// One whose directory nobody gave here comes back too, and is not used.
	if err := s.Restore("accounts/other", lose(t, s, "accounts/other", strings.Replace(sharedAccount, "work", "other", 1))); err != nil {
		t.Fatal(err)
	}
	if L := mustLoad(t, s); len(L.Accounts) != 1 || !warned(L, "accounts/other is not used") {
		t.Errorf("accounts = %v, warnings %v", L.Accounts, L.Warnings)
	}

	path := writeAgentFile(t, applier, "claude", "n", "now\n")
	s.setAgent(t, arrivingAgent)
	if _, err := s.CaptureAgentFiles(); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore("agents/my-agent", lose(t, s, "agents/my-agent", arrivingAgent)); err != nil {
		t.Fatal(err)
	}
	if kept, err := s.RenderArrived(nil); err != nil || len(kept) != 0 {
		t.Fatalf("RenderArrived kept %v, %v", kept, err)
	}
	if got := readAgentFile(t, path); got != "hi" {
		t.Errorf("the file is %q, want the one of the revision", got)
	}
}
