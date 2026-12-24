package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// chainServerConfigRuntime is a machine that places chains on fr's server and has
// a config of its own, with a login kept in loginDir.
func chainServerConfigRuntime(t *testing.T, fr *fakeRemote, loginDir string) Runtime {
	t.Helper()
	rt, _, _ := chainServerRuntime(t, fr)
	rt.Config = auditStore(t)
	putConfig(t, rt, config.Candidates, chainConfigCandidates)
	putConfig(t, rt, config.Agents, chainConfigAgent("Build it."))
	putConfig(t, rt, config.Actors, chainConfigActors(chainConfigList))
	logins, err := json.Marshal([]map[string]any{{"name": "work", "harness": "claude", "groups": []string{"test"}, "config_dir": loginDir}})
	if err != nil {
		t.Fatal(err)
	}
	putConfig(t, rt, config.Accounts, string(logins))
	return reloadedConfig(t, rt)
}

// putZen writes the server zen to the config: a placement on it is refused, and a
// chain on it is not pulled, without.
func putZen(t *testing.T, rt Runtime) {
	t.Helper()
	body, err := client.EncodeServers(remote.Servers{"zen": {URL: "https://zen:7777", Fingerprint: "sha256:00"}})
	if err != nil {
		t.Fatal(err)
	}
	putConfig(t, rt, config.Servers, string(body))
}

// Every actor any step can reach is in the create, the ones late in the chain
// too, and nothing in it says where this machine keeps anything.
func TestEveryStepsSettingsAreSentAtTheStart(t *testing.T) {
	t.Parallel()
	fr := chainServerFake()
	fr.createChainResp.Notice = "actor builder: the round runs at edit"
	loginDir := t.TempDir()
	rt := chainServerConfigRuntime(t, fr, loginDir)
	opts := chainServerOpts(t)
	on := true
	opts.Security = &on

	res, err := ChainStart(context.Background(), rt, opts)
	if err != nil {
		t.Fatalf("ChainStart: %v", err)
	}
	if res.Notice != fr.createChainResp.Notice {
		t.Errorf("notice = %q, want the server's", res.Notice)
	}
	sent := fr.createChainReq.Settings
	if got, want := slices.Sorted(maps.Keys(sent)), []string{"builder", "lite-planner", "reviewer", "security"}; !slices.Equal(got, want) {
		t.Fatalf("sent actors = %v, want %v", got, want)
	}
	for actor, s := range sent {
		if got := settingsRefs(s); !slices.Equal(got, []string{"claude/test/m", "claude/other/m"}) {
			t.Errorf("%s candidates = %v, want the actor's whole list", actor, got)
		}
		if got := s.Logins["claude/test"]; !slices.Equal(got, []string{"work"}) {
			t.Errorf("%s logins = %v, want the name of this machine's", actor, s.Logins)
		}
	}
	if agent := sent["builder"].Agents["mine"].Files["claude"]; !strings.Contains(string(agent), "Build it.") {
		t.Errorf("builder agent = %q, want its file", agent)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(fr.createChainReq)
	if err != nil {
		t.Fatal(err)
	}
	row := chainStoredRow(t, rt, "shop")
	mirror := string(row.SettingsJSON) + string(row.RoundSettingsJSON)
	for _, path := range []string{loginDir, home, rt.Store.Dir("shop")} {
		if strings.Contains(string(body), path) || strings.Contains(mirror, path) {
			t.Errorf("%s is in the create or in this machine's record of it", path)
		}
	}
}

// A resume sends the config as it is now, for the workflow the resume leaves:
// one that turns the security step on sends its actor too.
func TestServerChainResumeSendsTheCurrentSettings(t *testing.T) {
	t.Parallel()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
	fr.chainResumeResp.Notice = "actor builder: the round runs at edit"
	rt := chainServerConfigRuntime(t, fr, t.TempDir())
	seedServerChain(t, rt, "shop")
	rt = replaceMachineConfig(t, rt)

	on := true
	res, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop", Security: &on})
	if err != nil {
		t.Fatalf("ChainResume: %v", err)
	}
	if res.Notice != fr.chainResumeResp.Notice {
		t.Errorf("notice = %q, want the server's", res.Notice)
	}
	sent := fr.chainResumeReq.Settings
	if got, want := slices.Sorted(maps.Keys(sent)), []string{"builder", "lite-planner", "reviewer", "security"}; !slices.Equal(got, want) {
		t.Fatalf("sent actors = %v, want %v", got, want)
	}
	for actor, s := range sent {
		if got := settingsRefs(s); !slices.Equal(got, []string{"claude/late/m"}) {
			t.Errorf("%s candidates = %v, want the current claude/late/m", actor, got)
		}
	}
	if fr.chainResumeReq.Params["scan"] != "true" {
		t.Errorf("params = %v, want the scan on", fr.chainResumeReq.Params)
	}
	inst, err := installation.Load(rt.Store.Root())
	if err != nil {
		t.Fatal(err)
	}
	if fr.chainResumeReq.ClientInstallation != inst.ID || !recordIDRe.MatchString(fr.chainResumeReq.ClientActorIDs["security"]) {
		t.Errorf("links = %q %v, want this machine's and an id for the security member", fr.chainResumeReq.ClientInstallation, fr.chainResumeReq.ClientActorIDs)
	}
}

// A resume refused before the server is asked keeps the halt's undelivered
// message: the chain is still halted and nobody was told.
func TestRefusedServerChainResumeKeepsTheQueuedHalt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		old  bool
		edit func(Runtime)
		want string
	}{
		"an older server": {old: true, edit: func(Runtime) {}, want: "upgrade relevo on server zen"},
		"a gone actor": {edit: func(rt Runtime) {
			putConfig(t, rt, config.Actors, `{"builder":{"agent":"mine","candidates":["claude/late/m"]}}`)
		}, want: "lite-planner"},
	} {
		fr := chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
		fr.noChainSettings = tc.old
		rt := chainServerConfigRuntime(t, fr, t.TempDir())
		seedServerChain(t, rt, "shop")
		if err := rt.Store.WithLock(func(tx *store.Tx) error {
			return tx.AppendLog("shop", store.LogEntry{
				TS: rt.Now().UTC(), Round: 1, Direction: store.DirToMasterMind, Kind: store.KindChain, Payload: "chain shop halted",
			})
		}); err != nil {
			t.Fatal(err)
		}
		tc.edit(rt)
		_, err := ChainResume(context.Background(), reloadedConfig(t, rt), ResumeOptions{Name: "shop"})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %q", name, err, tc.want)
		}
		if fr.chainResumeReq.Settings != nil {
			t.Errorf("%s: the resume was posted", name)
		}
		if got := len(chainPendingChain(t, rt, "shop")); got != 1 {
			t.Errorf("%s: undelivered halts = %d, want the one", name, got)
		}
	}
}

// What a server answers about the settings is the person's to act on, not a
// failure of relevo.
func TestServersAnswerAboutChainSettingsIsARefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code remote.Code
		want error
	}{
		{remote.CodeInvalid, refusal.ErrRefused},
		{remote.CodeTierAboveMax, resolve.ErrTierAboveMax},
	} {
		answer := &client.HTTPError{Status: http.StatusUnprocessableEntity, Body: remote.ErrorBody{Code: tc.code, Message: "actor reviewer: no"}}

		fr := chainServerFake()
		fr.createChainErr = answer
		rt, _, _ := chainServerRuntime(t, fr)
		if _, err := ChainStart(context.Background(), rt, chainServerOpts(t)); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "actor reviewer: no") {
			t.Errorf("start, %s: err = %v", tc.code, err)
		}

		fr = chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
		fr.chainResumeErr = answer
		rt = chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")
		if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"}); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "actor reviewer: no") {
			t.Errorf("resume, %s: err = %v", tc.code, err)
		}
	}
}

// What a server would refuse, and what it must never be told, is refused on this
// machine, at a start and at a resume, and nothing is posted.
func TestChainSettingsThatMustNotLeaveAreRefused(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Ten candidates of 256 KB are under one actor's cap and over it for four.
	long := slices.Repeat([]string{strings.Repeat("x", 4000)}, 64)
	var huge []map[string]any
	var names []string
	for i := range 10 {
		model := fmt.Sprintf("m%d", i)
		huge = append(huge, map[string]any{"harness": "claude", "provider": "test", "model": model, "limit_patterns": long})
		names = append(names, "claude/test/"+model)
	}
	candidates, err := json.Marshal(huge)
	if err != nil {
		t.Fatal(err)
	}
	list, err := json.Marshal(names)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		edit    func(Runtime)
		gate    string
		params  map[string]string
		cleanup string // of a start alone: a resume has none
		want    string
	}{
		"a directory of this machine": {edit: func(rt Runtime) {
			putConfig(t, rt, config.Agents, chainConfigAgent("Read "+home+"/notes first."))
		}, want: "actor builder: the round's settings name a directory"},
		"more than the cap": {edit: func(rt Runtime) {
			putConfig(t, rt, config.Candidates, string(candidates))
			putConfig(t, rt, config.Actors, chainConfigActors(string(list)))
		}, want: "for the chain, over the"},
		"a check in this machine's home":      {gate: home + "/bin/check.sh", want: "the chain's workflow names a directory"},
		"a check that goes there first":       {gate: "cd " + home + "/x && make", want: "the chain's workflow names a directory"},
		"a check given as a param":            {params: map[string]string{"gate": home + "/bin/check.sh"}, want: "the chain's workflow names a directory"},
		"a cleanup command in the same place": {cleanup: home + "/bin/clean.sh", want: "the chain's workflow names a directory"},
	} {
		if tc.edit == nil {
			tc.edit = func(Runtime) {}
		}
		fr := chainServerFake()
		// Without it the cleanup is dropped before anything is sent.
		fr.whoAmIResp.Features = append(fr.whoAmIResp.Features, remote.FeatureCleanup)
		rt := chainServerConfigRuntime(t, fr, t.TempDir())
		tc.edit(rt)
		on := true
		opts := chainServerOpts(t)
		opts.Security = &on
		opts.Gate, opts.Params, opts.Cleanup = tc.gate, tc.params, tc.cleanup
		if _, err := ChainStart(context.Background(), reloadedConfig(t, rt), opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("start with %s: err = %v, want %q", name, err, tc.want)
		}
		if fr.createChainReq.Settings != nil {
			t.Errorf("start with %s: the chain was posted", name)
		}
		if tc.cleanup != "" {
			continue
		}

		fr = chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
		rt = chainServerConfigRuntime(t, fr, t.TempDir())
		seedServerChain(t, rt, "shop")
		tc.edit(rt)
		if _, err := ChainResume(context.Background(), reloadedConfig(t, rt), ResumeOptions{Name: "shop", Security: &on, Gate: tc.gate, Params: tc.params}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("resume with %s: err = %v, want %q", name, err, tc.want)
		}
		if fr.chainResumeReq.Settings != nil {
			t.Errorf("resume with %s: it was posted", name)
		}
	}
}

// The repository of a chain is a directory of this machine wherever it is, so a
// check that names it is refused outside the home directory too.
func TestServerChainsCheckNamingItsRepositoryIsRefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const want = "the chain's workflow names a directory"
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	fr := chainServerFake()
	rt := chainServerConfigRuntime(t, fr, t.TempDir())
	opts := chainServerOpts(t)
	opts.Gate = "make -C " + repo
	if _, err := ChainStart(context.Background(), rt, opts); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("start: err = %v, want %q", err, want)
	}

	fr = chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
	rt = chainServerConfigRuntime(t, fr, t.TempDir())
	seedServerChain(t, rt, "shop")
	gate := "make -C " + chainStoredRow(t, rt, "shop").Repo
	if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop", Gate: gate}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("resume: err = %v, want %q", err, want)
	}
}

// A chain started below the root of its repository refuses the root too, in the
// check and in what an agent says, at the start and at a resume.
func TestServerChainStartedInASubdirectoryRefusesItsRepository(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, sub, _ := repoWithSubdir(t)
	t.Chdir(sub)
	for name, tc := range map[string]struct{ gate, agent, want string }{
		"check": {gate: "make -C " + root, agent: "Build it.", want: "the chain's workflow names a directory"},
		"agent": {agent: "Read " + root + "/notes first.", want: "actor builder: the round's settings name a directory"},
	} {
		fr := chainServerFake()
		rt := chainServerConfigRuntime(t, fr, t.TempDir())
		putConfig(t, rt, config.Agents, chainConfigAgent(tc.agent))
		opts := chainServerOpts(t)
		opts.Gate = tc.gate
		if _, err := ChainStart(context.Background(), reloadedConfig(t, rt), opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("start with the %s: err = %v, want %q", name, err, tc.want)
		}
		if fr.createChainReq.Settings != nil {
			t.Errorf("start with the %s: the chain was posted", name)
		}

		fr = chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
		rt = chainServerConfigRuntime(t, fr, t.TempDir())
		putConfig(t, rt, config.Agents, chainConfigAgent(tc.agent))
		seedServerChain(t, rt, "shop")
		editChainRow(t, rt, "shop", func(c *db.ChainRow) { c.Repo = sub })
		if _, err := ChainResume(context.Background(), reloadedConfig(t, rt), ResumeOptions{Name: "shop", Gate: tc.gate}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("resume with the %s: err = %v, want %q", name, err, tc.want)
		}
		if fr.chainResumeReq.Settings != nil {
			t.Errorf("resume with the %s: it was posted", name)
		}
	}
}

// The check of a placed chain may name this repository's own layout: what leaves
// is refused for the directories of this machine and for nothing else.
func TestServerChainsCheckIsSentAsGiven(t *testing.T) {
	t.Parallel()
	fr := chainServerFake()
	rt := chainServerConfigRuntime(t, fr, t.TempDir())
	opts := chainServerOpts(t)
	opts.Gate = "cd sub && /usr/bin/make check"
	if _, err := ChainStart(context.Background(), rt, opts); err != nil {
		t.Fatalf("ChainStart: %v", err)
	}
	if !strings.Contains(string(fr.createChainReq.Workflow), "/usr/bin/make check") {
		t.Errorf("workflow = %s, want the check", fr.createChainReq.Workflow)
	}
}

// pinnedReviewer is view after its server answered who runs the reviewer.
func pinnedReviewer(view remote.ChainView, token string, pinned bool) remote.ChainView {
	view.Members = slices.Clone(view.Members)
	for i, m := range view.Members {
		if m.Part == chain.MemberReviewer {
			view.Members[i].View.Candidate, view.Members[i].Pinned = token, pinned
		}
	}
	return view
}

// A plain resume keeps the candidate a person named while its server still runs
// the member on it, also one its actor has switched off, and stops when a limit
// moved the member off it.
func TestServerChainResumeKeepsAPin(t *testing.T) {
	t.Parallel()
	const named = "claude/late/m"
	for name, tc := range map[string]struct {
		pin    map[string]string // of the start
		token  string            // what the server runs at the halt
		pinned bool
		want   []string
	}{
		"named at the start":   {pin: map[string]string{"reviewer": named}, token: named, pinned: true, want: []string{named, "claude/test/m", "claude/other/m"}},
		"named at a resume":    {token: named, pinned: true, want: []string{named, "claude/test/m", "claude/other/m"}},
		"moved off by a limit": {pin: map[string]string{"reviewer": named}, token: "claude/other/m", want: []string{"claude/test/m", "claude/other/m"}},
		"picked and not named": {token: "claude/other/m", want: []string{"claude/test/m", "claude/other/m"}},
	} {
		fr := chainPullFake(chainPullView("shop", string(chain.StatusHalted), 0, 0, 0))
		fr.whoAmIResp = chainServerFake().whoAmIResp
		first := named
		if tc.pin == nil {
			first = "claude/test/m"
		}
		fr.createChainResp = pinnedReviewer(chainServerView("shop", seedRemoteBase), first, tc.pin != nil)
		rt := chainServerConfigRuntime(t, fr, t.TempDir())
		putConfig(t, rt, config.Actors, chainConfigActors(`["claude/test/m","claude/other/m",{"candidate":"claude/late/m","off":true}]`))
		putZen(t, rt)
		rt = reloadedConfig(t, rt)
		opts := chainServerOpts(t)
		opts.Candidates = tc.pin
		if _, err := ChainStart(context.Background(), rt, opts); err != nil {
			t.Fatalf("%s: ChainStart: %v", name, err)
		}
		if got := chainBinding(t, rt, "shop-rev").BuilderPinned; got != (tc.pin != nil) {
			t.Errorf("%s: reviewer pinned %t after the start", name, got)
		}

		fr.getChainResp = pinnedReviewer(fr.getChainResp, tc.token, tc.pinned)
		pullRounds(t, rt, "shop")
		if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"}); err != nil {
			t.Fatalf("%s: ChainResume: %v", name, err)
		}
		if got := settingsRefs(fr.chainResumeReq.Settings["reviewer"]); !slices.Equal(got, tc.want) {
			t.Errorf("%s: the resume sends %v, want %v", name, got, tc.want)
		}
		if len(fr.chainResumeReq.Named) != 0 {
			t.Errorf("%s: named = %v, want nobody: this resume named nobody", name, fr.chainResumeReq.Named)
		}
	}
}

// A pin for a part the chain does not have is refused here: the settings have no
// place for it, so the server would never know it was asked for.
func TestServerChainResumeRefusesAPinWithoutAMember(t *testing.T) {
	t.Parallel()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 0, 0))
	rt := chainServerConfigRuntime(t, fr, t.TempDir())
	seedServerChain(t, rt, "shop")
	_, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop", Candidates: map[string]string{"security": "claude/test/m"}})
	if !errors.Is(err, refusal.ErrRefused) || !strings.Contains(err.Error(), "no security member to pin") {
		t.Errorf("err = %v, want the part refused", err)
	}
	if fr.chainResumeReq.Settings != nil {
		t.Error("the resume was posted")
	}
}
