package relevo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

var securityChainMembers = []string{"shop", "shop-rev", "shop-plan", "shop-sec"}

// haltedConfigChain starts a chain with a security step on a machine with a
// config of its own, and halts it through its builder.
func haltedConfigChain(t *testing.T, rt Runtime, opts ChainOptions) {
	t.Helper()
	on := true
	opts.Security = &on
	startedChain(t, rt, opts)
	chainBuilderClose(t, rt, "shop", chainHaltedBody("stuck"))
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusHalted) {
		t.Fatalf("chain status = %q, want halted", row.Status)
	}
}

func resumeShop(t *testing.T, rt Runtime, opts ResumeOptions) {
	t.Helper()
	opts.Name = "shop"
	if _, err := ChainResume(context.Background(), rt, opts); err != nil {
		t.Fatalf("ChainResume: %v", err)
	}
}

// A resume replaces everything a chain runs with, and the steps that had not
// begun run with it too. The candidate every member had is gone from the
// config, so each takes the first it can run now.
func TestResumedChainUsesCurrentSettings(t *testing.T) {
	t.Parallel()
	for name, stored := range map[string]bool{"with settings": true, "stored without settings": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := chainConfigRuntime(t)
			haltedConfigChain(t, rt, ChainOptions{})
			if !stored {
				dropStoredRounds(t, rt, "shop")
			}
			rt = replaceMachineConfig(t, rt)
			resumeShop(t, rt, ResumeOptions{})

			rounds := storedRounds(t, rt, "shop")
			if len(rounds) != 4 {
				t.Fatalf("stored actors = %d, want all four of the chain", len(rounds))
			}
			for actor, s := range rounds {
				if got := settingsRefs(s); !slices.Equal(got, []string{"claude/late/m"}) {
					t.Errorf("%s candidates = %v, want the current claude/late/m", actor, got)
				}
			}
			if agent := rounds["builder"].Agents["mine"].Files["claude"]; !strings.Contains(string(agent), "Something else.") {
				t.Errorf("builder agent = %q, want the current one", agent)
			}
			for member, got := range walkChainAfterEdit(t, rt) {
				if got != "claude/late/m" {
					t.Errorf("%s ran %q, want claude/late/m of the current config", member, got)
				}
			}
			if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusDone) {
				t.Errorf("chain = %s (%s), want done", row.Status, row.Reason)
			}
		})
	}
}

// A member goes on with the model it knows the work from while its actor still
// lists it, at the tier the actor has now.
func TestResumeKeepsAListedCandidateAtTheCurrentTier(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	haltedConfigChain(t, rt, ChainOptions{})
	if tier := chainBinding(t, rt, "shop").Tier; tier == "yolo" {
		t.Fatalf("builder tier = %q before the edit, want another", tier)
	}
	putConfig(t, rt, config.Policy, `{"max_tier":"yolo"}`)
	putConfig(t, rt, config.Actors, strings.Replace(chainConfigActors(`["claude/other/m","claude/test/m"]`), `"agent":"mine"`, `"agent":"mine","tier":"yolo"`, 1))
	rt = reloadedConfig(t, rt)
	resumeShop(t, rt, ResumeOptions{})

	for _, name := range securityChainMembers {
		if got := chainBinding(t, rt, name).BuilderCandidate; got != "claude/test/m" {
			t.Errorf("%s = %q, want it kept on claude/test/m", name, got)
		}
	}
	if got := chainBinding(t, rt, "shop").Tier; got != "yolo" {
		t.Errorf("builder tier = %q, want the current yolo", got)
	}
	if got := settingsRefs(storedRounds(t, rt, "shop")["builder"]); !slices.Equal(got, []string{"claude/other/m", "claude/test/m"}) {
		t.Errorf("stored candidates = %v, want the current order", got)
	}
}

// A candidate a person named stays named, whatever the list's order; one that is
// gone is replaced and the member is no longer pinned.
func TestResumeKeepsAPinWhileItsCandidateExists(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		list, want string
		pinned     bool
	}{
		{`["claude/test/m","claude/other/m"]`, "claude/other/m", true},
		{`["claude/test/m"]`, "claude/test/m", false},
	} {
		rt := chainConfigRuntime(t)
		haltedConfigChain(t, rt, ChainOptions{Candidates: map[string]string{"reviewer": "claude/other/m"}})
		putConfig(t, rt, config.Actors, chainConfigActors(tc.list))
		rt = reloadedConfig(t, rt)
		resumeShop(t, rt, ResumeOptions{})

		b := chainBinding(t, rt, "shop-rev")
		if b.BuilderCandidate != tc.want || b.BuilderPinned != tc.pinned {
			t.Errorf("list %s: reviewer = %q pinned %t, want %q pinned %t", tc.list, b.BuilderCandidate, b.BuilderPinned, tc.want, tc.pinned)
		}
		if got := settingsRefs(storedRounds(t, rt, "shop")["reviewer"]); got[0] != tc.want {
			t.Errorf("list %s: stored candidates = %v, want %q first", tc.list, got, tc.want)
		}
	}
}

// No flag names the builder's actor, so a gone one names its param.
func TestResumeNamesTheParamOfAGoneBuilder(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	own := strings.Replace(chainConfigActors(chainConfigList), `"builder":`, `"own":`, 1)
	putConfig(t, rt, config.Actors, own)
	rt = reloadedConfig(t, rt)
	haltedConfigChain(t, rt, ChainOptions{Params: map[string]string{"builder": "own"}})

	putConfig(t, rt, config.Actors, chainConfigActors(chainConfigList))
	_, err := ChainResume(context.Background(), reloadedConfig(t, rt), ResumeOptions{Name: "shop"})
	if !errors.Is(err, resolve.ErrUnknownRole) || !strings.Contains(err.Error(), "--param builder=<other>") {
		t.Errorf("err = %v, want the param that gives the chain another builder", err)
	}
}

// A login that is no longer configured cannot run anything, so its member gets
// one that is.
func TestResumeReplacesAGoneLogin(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	logins := func(name string) {
		dir := t.TempDir()
		body, err := json.Marshal([]map[string]any{{"name": name, "harness": "claude", "groups": []string{"test"}, "config_dir": dir}})
		if err != nil {
			t.Fatal(err)
		}
		putConfig(t, rt, config.Accounts, string(body))
		rt = reloadedConfig(t, rt)
	}
	logins("work")
	haltedConfigChain(t, rt, ChainOptions{})
	if got := chainBinding(t, rt, "shop-rev").BuilderAccount; got != "work" {
		t.Fatalf("reviewer login = %q, want work", got)
	}
	logins("home")
	resumeShop(t, rt, ResumeOptions{})
	for _, name := range securityChainMembers {
		if b := chainBinding(t, rt, name); b.BuilderAccount != "home" || b.BuilderCandidate != "claude/test/m" {
			t.Errorf("%s = %q on login %q, want claude/test/m on home", name, b.BuilderCandidate, b.BuilderAccount)
		}
	}
}

// All or nothing: a resume that cannot use the current config, and one that
// fails after it wrote, leave the settings, the members and the halt as they
// were.
func TestRefusedResumeKeepsTheOldSettings(t *testing.T) {
	snapshot := func(rt Runtime) (db.ChainRow, []store.Binding) {
		var out []store.Binding
		for _, name := range securityChainMembers {
			b := chainBinding(t, rt, name)
			b.UpdatedAt = b.CreatedAt
			out = append(out, b)
		}
		return chainStoredRow(t, rt, "shop"), out
	}
	refused := func(rt Runtime) error {
		t.Helper()
		row, members := snapshot(rt)
		_, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"})
		if err == nil {
			t.Fatal("ChainResume = nil, want a refusal")
		}
		nowRow, nowMembers := snapshot(rt)
		if !bytes.Equal(nowRow.SettingsJSON, row.SettingsJSON) || !bytes.Equal(nowRow.RoundSettingsJSON, row.RoundSettingsJSON) || nowRow.Status != string(chain.StatusHalted) || nowRow.Reason != row.Reason {
			t.Errorf("the chain changed: %s (%s)", nowRow.Status, nowRow.Reason)
		}
		if !reflect.DeepEqual(nowMembers, members) {
			t.Errorf("members = %+v, want %+v", nowMembers, members)
		}
		return err
	}

	rt := chainConfigRuntime(t)
	haltedConfigChain(t, rt, ChainOptions{})
	putConfig(t, rt, config.Actors, `{"builder":{"agent":"mine","candidates":["claude/late/m"]}}`)
	gone := reloadedConfig(t, rt)
	if err := refused(gone); !errors.Is(err, resolve.ErrUnknownRole) || !strings.Contains(err.Error(), "--planner-actor <other>") {
		t.Errorf("err = %v, want the gone actor and the flag that replaces it", err)
	}

	rt = replaceMachineConfig(t, rt)
	failure := errors.New("injected post-write failure")
	wrote := false
	chainResumePostWriteHook = func(tx *store.Tx, c db.ChainRow) error {
		b, err := tx.Load("shop-rev")
		wrote = err == nil && b.BuilderCandidate == "claude/late/m"
		return failure
	}
	defer func() { chainResumePostWriteHook = nil }()
	if err := refused(rt); !errors.Is(err, failure) {
		t.Errorf("err = %v, want the injected failure", err)
	}
	if !wrote {
		t.Error("the hook ran before the members were written, so the rollback was not exercised")
	}
}

// What a chain runs with that another machine owns is that machine's to say: a
// resume on the host it runs on would fill it from the host's own config.
func TestResumeOnTheHostOfAnothersChainIsRefused(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	haltedConfigChain(t, rt, ChainOptions{})
	b := chainBinding(t, rt, "shop")
	b.Owner = "SHA256:someone"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	before := chainStoredRow(t, rt, "shop")
	_, err := ChainResume(context.Background(), replaceMachineConfig(t, rt), ResumeOptions{Name: "shop"})
	if err == nil || !strings.Contains(err.Error(), "belongs to another machine") {
		t.Errorf("err = %v, want it sent to the chain's own machine", err)
	}
	if after := chainStoredRow(t, rt, "shop"); !bytes.Equal(after.RoundSettingsJSON, before.RoundSettingsJSON) || after.Status != string(chain.StatusHalted) {
		t.Errorf("the chain changed: %s", after.Status)
	}
}

// A round that is open runs with the candidate its member has, so a resume that
// would give the member another is refused until the round ends.
func TestResumeLeavesAMemberWithAnOpenRound(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	haltedConfigChain(t, rt, ChainOptions{})
	rev := chainBinding(t, rt, "shop-rev")
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.AppendLog("shop-rev", store.LogEntry{
			TS: rt.Now().UTC(), Round: rev.Round, Direction: store.DirToBuilder, Kind: store.KindPrompt,
			Path: rt.Store.PromptPath("shop-rev", rev.Round), Confirmed: true,
		})
	}); err != nil {
		t.Fatal(err)
	}
	_, err := ChainResume(context.Background(), replaceMachineConfig(t, rt), ResumeOptions{Name: "shop"})
	var open *RoundOpenError
	if !errors.As(err, &open) || open.Member != "shop-rev" {
		t.Errorf("err = %v, want the reviewer's open round named", err)
	}
	for _, name := range securityChainMembers {
		if got := chainBinding(t, rt, name).BuilderCandidate; got != "claude/test/m" {
			t.Errorf("%s = %q after the refusal, want claude/test/m", name, got)
		}
	}

	// Without a change to the member the open round is nobody's concern.
	resumeShop(t, reloadedConfigWith(t, rt, chainConfigActors(chainConfigList)), ResumeOptions{})
}

// reloadedConfigWith is rt after its actors became actors and the candidates
// what they were at the start.
func reloadedConfigWith(t *testing.T, rt Runtime, actors string) Runtime {
	t.Helper()
	putConfig(t, rt, config.Candidates, chainConfigCandidates)
	putConfig(t, rt, config.Actors, actors)
	return reloadedConfig(t, rt)
}
