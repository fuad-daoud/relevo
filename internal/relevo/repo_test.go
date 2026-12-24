package relevo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// The per-repository settings: the identity the section keys on, the gate rule
// that reads one entry's gate as the tier between the flag and the policy
// default, and the repos config section every open tests a write inside.

// reposRootCommit is the root commit the tests' fake gits answer. The
// repositories' settings key on remote.RepoID of it, never the raw SHA (see
// TestRepoKeyIsTheRootCommitID).
const reposRootCommit = "2222222222222222222222222222222222222222"

// reposKeyOf is the identity remote.RepoID gives the test root commit.
func reposKeyOf(t *testing.T) string {
	t.Helper()
	id, err := remote.RepoID(reposRootCommit)
	if err != nil {
		t.Fatalf("remote.RepoID(%q): %v", reposRootCommit, err)
	}
	return id
}

// runtimeWithRepos is newTestRuntime whose config store carries one repos
// entry at the test root commit's identity, with the given gate.
func runtimeWithRepos(t *testing.T, fg *fakeGit, gate string) (Runtime, string) {
	t.Helper()
	id, err := remote.RepoID(reposRootCommit)
	if err != nil {
		t.Fatalf("remote.RepoID: %v", err)
	}
	body := fmt.Sprintf(`{%q:{"name":"shop","gate":%q}}`, id, gate)
	st := auditStore(t)
	if _, err := st.As("test", "seed repos").Put(config.Repos, []byte(body)); err != nil {
		t.Fatalf("Put(repos %s): %v", body, err)
	}
	rt := newTestRuntime(t, fg)
	rt.Config = st
	rt.Policy = policyWithGate("go vet ./...", nil)
	return rt, id
}

// seedOneRepos stores one section body through the store, for tests that need
// only one write.
func seedOneRepos(t *testing.T, st *config.Store, body string) {
	t.Helper()
	if _, err := st.As("test", "write "+string(config.Repos)).Put(config.Repos, []byte(body)); err != nil {
		t.Fatalf("Put(repos): %v", err)
	}
}

// TestResolveGatePrefersRepoOverPolicy pins the four living tiers plus the
// flag tiers: --no-gate wins over everything, an explicit --gate is used as
// given, an unset flag takes the repository's own gate before the policy
// default, and a tree with no settings and no policy takes no gate. Swapping
// the repo and policy tiers is the mutation this test catches.
func TestResolveGatePrefersRepoOverPolicy(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		gate       string
		noGate     bool
		repo       RepoSettings
		hasPolicy  bool
		cmd, built string
	}{
		{"the flag wins over the repo", "--gate", false, RepoSettings{Gate: "make check"}, true, "--gate", resolve.GateSourceFlag},
		{"no-gate beats the repo", "x", true, RepoSettings{Gate: "make check"}, true, "", ""},
		{"the repo beats the policy", "", false, RepoSettings{Gate: "make check"}, true, "make check", resolve.GateSourceRepo},
		{"the policy tier when the repo sets nothing", "", false, RepoSettings{}, true, "go vet ./...", resolve.GateSourcePolicy},
		{"none when the repo and the policy are both empty", "", false, RepoSettings{}, false, "", ""},
	}
	for _, tc := range cases {
		pol := policy.Policy{}
		if tc.hasPolicy {
			pol = policyWithGate("go vet ./...", nil)
		}
		got := resolveGateFor(tc.gate, tc.noGate, pol, true, tc.repo)
		if got.Command != tc.cmd || got.Source != tc.built {
			t.Errorf("%s: resolveGateFor = %+v, want {%q %q}", tc.name, got, tc.cmd, tc.built)
		}
	}
}

// TestResolveGateTakesNoGateForARoleThatDoesNotCheck pins the role rule where
// the seed's judgement call keeps it: a role whose check flag is off takes no
// gate even when its repository sets one, because the role rule decides
// whether any check runs at all, not which tier supplies it. Dropping the
// roleChecks guard is the mutation this test catches.
func TestResolveGateTakesNoGateForARoleThatDoesNotCheck(t *testing.T) {
	t.Parallel()

	repo := RepoSettings{Key: "ident", Gate: "make check"}
	pol := policyWithGate("go vet ./...", nil)

	got := resolveGateFor("", false, pol, false, repo)
	if got.Command != "" || got.Source != "" {
		t.Errorf("resolveGateFor(a reader with a repo gate) = %+v, want no gate at all", got)
	}
}

// TestRepoKeyIsTheRootCommitID pins the identity: remote.RepoID over the root
// commit, the lower-case hex sha256 the wire already travels -- never the raw
// 40-hex root SHA itself. Keying on the raw SHA is the mutation this test
// catches.
func TestRepoKeyIsTheRootCommitID(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{rootCommitSHA: reposRootCommit}
	key, ok, err := RepoKey(context.Background(), fg, "/repo")
	if err != nil {
		t.Fatalf("RepoKey: %v", err)
	}
	if !ok {
		t.Fatal("RepoKey ok = false, want true for a root commit that answers")
	}
	if want := reposKeyOf(t); key != want {
		t.Errorf("RepoKey = %q, want the repo id %q", key, want)
	}
	if key == reposRootCommit {
		t.Errorf("RepoKey = the raw root SHA %q, want remote.RepoID's hash of it", key)
	}
	if len(fg.rootCommitCalls) != 1 || fg.rootCommitCalls[0].Dir != "/repo" {
		t.Errorf("RootCommit calls = %+v, want one call named /repo", fg.rootCommitCalls)
	}
}

// TestRepoKeyWithoutCommitsIsNoSettings pins the failure table: a repository
// with no commits, a directory that is not a repository and a git that cannot
// answer each read as ok=false with no error, and any other error propagates.
// Turning one of the three into its error is the mutation this test catches.
func TestRepoKeyWithoutCommitsIsNoSettings(t *testing.T) {
	t.Parallel()

	for _, err := range []error{git.ErrRefMissing, git.ErrNotRepo, git.ErrGitUnavailable} {
		fg := &fakeGit{rootCommitErr: err}
		key, ok, got := RepoKey(context.Background(), fg, "/repo")
		if got != nil {
			t.Errorf("RepoKey after %v = %v, want no error", err, got)
		}
		if key != "" {
			t.Errorf("RepoKey after %v = %q, want no identity", err, key)
		}
		if ok {
			t.Errorf("RepoKey after %v: ok = true, want no settings", err)
		}
	}

	fg := &fakeGit{rootCommitErr: errors.New("disk on fire")}
	if _, _, got := RepoKey(context.Background(), fg, "/repo"); got == nil {
		t.Error("RepoKey after an unknown git error = nil, want the error to propagate")
	}
}

// TestRepoSettingsCostsNoGitWhenTheSectionIsEmpty pins the cheap path: a
// machine whose repos section is absent reads no git at all, so a machine
// that never used the feature pays nothing and a git that cannot answer
// cannot break its binds. Moving the RepoKey call above the empty-section
// check is the mutation this test catches.
func TestRepoSettingsCostsNoGitWhenTheSectionIsEmpty(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{rootCommitSHA: reposRootCommit}
	rt := newTestRuntime(t, fg)
	st := auditStore(t)
	seedOneRepos(t, st, `{}`) // a section present, but with no entry either
	rt.Config = st

	set, err := RepoSettingsFor(context.Background(), rt, "/repo")
	if err != nil {
		t.Fatalf("RepoSettingsFor: %v", err)
	}
	if set != (RepoSettings{}) {
		t.Errorf("RepoSettingsFor = %+v, want the zero value", set)
	}
	if fg.calls != 0 {
		t.Errorf("git calls = %d, want zero: an empty section must not reach git", fg.calls)
	}

	// A machine with no section at all is the same answer.
	rt2 := newTestRuntime(t, fg)
	rt2.Config = auditStore(t)
	set, err = RepoSettingsFor(context.Background(), rt2, "/repo")
	if err != nil {
		t.Fatalf("RepoSettingsFor(no section): %v", err)
	}
	if set != (RepoSettings{}) || fg.calls != 0 {
		t.Errorf("RepoSettingsFor(no section) = %+v after %d git calls, want the zero value and zero calls", set, fg.calls)
	}
}

// TestRepoSettingsReadsTheEntryForThisRepositoryOnly pins that the entry read
// is the one this repository's identity keys, and an identity the section
// does not name reads as the zero value with no error.
func TestRepoSettingsReadsTheEntryForThisRepositoryOnly(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{rootCommitSHA: reposRootCommit}
	rt, key := runtimeWithRepos(t, fg, "make check")

	set, err := RepoSettingsFor(context.Background(), rt, "/repo")
	if err != nil {
		t.Fatalf("RepoSettingsFor: %v", err)
	}
	want := RepoSettings{Key: key, Name: "shop", Gate: "make check"}
	if set != want {
		t.Errorf("RepoSettingsFor = %+v, want %+v", set, want)
	}

	// A tree whose identity the section does not name.
	fg.rootCommitSHA = "3333333333333333333333333333333333333333"
	set, err = RepoSettingsFor(context.Background(), rt, "/repo")
	if err != nil {
		t.Fatalf("RepoSettingsFor(other tree): %v", err)
	}
	if set != (RepoSettings{}) {
		t.Errorf("RepoSettingsFor(other tree) = %+v, want the zero value", set)
	}
}

// TestRepoSettingsCarriesChainActors pins that a stored entry's actor fields
// come back on RepoSettings, with "" reading as unset like Gate. Blanking one
// mapped field is the mutation this test catches.
func TestRepoSettingsCarriesChainActors(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{rootCommitSHA: reposRootCommit}
	id := reposKeyOf(t)
	st := auditStore(t)
	seedOneRepos(t, st, fmt.Sprintf(`{%q:{"name":"shop","builder_actor":"relevo-builder","reviewer_actor":"relevo-reviewer","planner_actor":"relevo-lite-planner"}}`, id))
	rt := newTestRuntime(t, fg)
	rt.Config = st

	set, err := RepoSettingsFor(context.Background(), rt, "/repo")
	if err != nil {
		t.Fatalf("RepoSettingsFor: %v", err)
	}
	want := RepoSettings{Key: id, Name: "shop", BuilderActor: "relevo-builder", ReviewerActor: "relevo-reviewer", PlannerActor: "relevo-lite-planner"}
	if set != want {
		t.Errorf("RepoSettingsFor = %+v, want %+v", set, want)
	}
}

// TestBindStoresTheRepoGate pins the create path: a bind in a repository whose
// settings name a gate stores that gate, and a policy default the repository
// does not override stays behind it. Passing the zero record at the create's
// gate tier is the mutation this test catches.
func TestBindStoresTheRepoGate(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{
		headCommitID:  "1111111111111111111111111111111111111111",
		rootCommitSHA: reposRootCommit,
	}
	rt, _ := runtimeWithRepos(t, fg, "make check")

	b, err := Bind(context.Background(), rt, BindOptions{
		Name: "webshop", Candidate: testAgyRef, MasterMindID: testMasterMindName, CWD: "/repo",
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if b.Gate != "make check" {
		t.Errorf("binding gate = %q, want the repository's own make check", b.Gate)
	}
}

// TestBindIgnoresAGitThatCannotIdentifyTheTree pins the seed's rule that a
// directory git cannot identify holds no settings and a bind must not start
// failing because of it.
func TestBindIgnoresAGitThatCannotIdentifyTheTree(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{
		repoFactsOrigin:     "git@github.com:o/r.git",
		rootCommitErr:       git.ErrNotRepo,
		currentBranchResult: "main",
	}
	rt, _ := runtimeWithRepos(t, fg, "make check")

	b, err := Bind(context.Background(), rt, BindOptions{
		Name: "webshop", Candidate: testAgyRef, MasterMindID: testMasterMindName, CWD: "/repo",
	})
	if err != nil {
		t.Fatalf("Bind must tolerate a tree git cannot identify, got %v", err)
	}
	if b.Gate != "go vet ./..." {
		t.Errorf("binding gate = %q, want the policy's go vet ./...", b.Gate)
	}
}

// TestAddStoresTheRepoGate pins the local add path: a worktree add whose
// parent checkout (opts.Repo) settings name a gate stores that gate on the new
// binding, and rides the resolution back out for the CLI's printed line.
// Passing the zero record at the add's gate tier is the mutation this test
// catches.
func TestAddStoresTheRepoGate(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{headCommitID: "commit-head-123", rootCommitSHA: reposRootCommit}
	rt, _ := runtimeWithRepos(t, fg, "make check")

	res, err := Add(context.Background(), rt, AddOptions{
		Name: "api-auth", Branch: "feature/api-auth", Candidate: testAgyRef,
		MasterMindID: testMasterMindName, Repo: addRepo(t),
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got := res.Resolution.Gate; got.Command != "make check" || got.Source != resolve.GateSourceRepo {
		t.Errorf("resolution gate = %+v, want make check from the repo setting", got)
	}
	if res.Binding.Gate != "make check" {
		t.Errorf("binding gate = %q, want make check", res.Binding.Gate)
	}
}

// TestRemoteAddSendsTheRepoGate pins the remote add path: the repository's own
// settings are read on the client, the gate they name rides the create request
// on the wire, and the mirror's resolution names the tier. Keeping the create
// request's gate from another tier is the mutation this test catches.
func TestRemoteAddSendsTheRepoGate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fg := &fakeGit{
		headCommitID:  "1111111111111111111111111111111111111111",
		rootCommitSHA: reposRootCommit,
	}
	rt, _ := runtimeWithRepos(t, fg, "make check")
	fr := &fakeRemote{
		createBindingResp: remote.BindingView{
			Name:      "api",
			Candidate: "claude/anthropic/haiku",
		},
	}
	rt.Remote = fr
	rt.Candidates = haikuSet(t)

	res, err := Add(ctx, rt, AddOptions{
		Name: "api", Server: "zen", Repo: "/fake/repo", MasterMindID: testMasterMindName,
	})
	if err != nil {
		t.Fatalf("Add --server: %v", err)
	}
	if res.Binding.Gate != "make check" {
		t.Errorf("mirror Gate = %q, want the repository's own make check", res.Binding.Gate)
	}
	if got := res.Resolution.Gate; got.Command != "make check" || got.Source != resolve.GateSourceRepo {
		t.Errorf("mirror resolution gate = %+v, want make check from the repo setting", got)
	}
}

// TestChainStartTakesTheRepoGate pins the start path: a chain started on a
// remote builder in a repository whose settings name a gate stores it in the
// chain's Settings.Gate, rides the server create, and names the repository
// tier on the result. A local workflow start runs the check as a step, so the
// remote start is where the resolved check travels; the dry-run test pins the
// local workflow's param. Dropping the tier from chainSettings is the mutation
// this test catches.
func TestChainStartTakesTheRepoGate(t *testing.T) {
	t.Parallel()

	fr := chainCheckFake()
	rt, _, _ := chainRemoteRuntime(t, fr)
	stubRemoteSend(&rt)
	id, err := remote.RepoID(reposRootCommit)
	if err != nil {
		t.Fatalf("remote.RepoID: %v", err)
	}
	st := auditStore(t)
	seedOneRepos(t, st, fmt.Sprintf(`{%q:{"name":"shop","gate":"make check"}}`, id))
	rt.Config = st
	// A chain's settings are read from the config it starts on.
	putConfig(t, rt, config.Candidates, chainConfigCandidates)
	putConfig(t, rt, config.Agents, chainConfigAgent("Build it."))
	putConfig(t, rt, config.Actors, chainConfigActors(chainConfigList))
	rt.Policy = policyWithGate("go vet ./...", nil)

	res := startedChain(t, rt, ChainOptions{})

	if res.Check != "make check" || res.CheckSource != resolve.GateSourceRepo {
		t.Errorf("result check = %q (%q), want make check named from the repo setting", res.Check, res.CheckSource)
	}
	if got := storedSettings(t, res.Chain).Gate; got != "make check" {
		t.Errorf("settings gate = %q, want the repository's own make check", got)
	}
}

// TestChainDryRunFillsGateFromTheRepo pins the dry-run path: the workflow's
// gate param renders the repository's own gate, ahead of the policy default
// chainParamsFor would otherwise fill. Keeping pol.GateDefault() in the gate
// slot is the mutation this test catches.
func TestChainDryRunFillsGateFromTheRepo(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{headCommitID: "commit-head-123", rootCommitSHA: reposRootCommit}
	rt, _ := runtimeWithRepos(t, fg, "make check")
	if _, err := os.Getwd(); err != nil {
		t.Fatalf("Getwd: %v", err)
	}

	doc, err := ChainDryRun(context.Background(), rt, ChainOptions{Name: "shop"})
	if err != nil {
		t.Fatalf("ChainDryRun: %v", err)
	}
	for _, p := range doc.Params {
		if p.Name == "gate" {
			if p.Value != "make check" {
				t.Errorf("gate param = %q, want the repository's own make check", p.Value)
			}
			return
		}
	}
	t.Fatalf("the dry run took no params gate: %+v", doc.Params)
}

// TestRepoSettingsCarriesCleanup pins that a stored entry's cleanup fields
// come back on RepoSettings, with "" reading as unset like Gate. Blanking one
// mapped field is the mutation this test catches.
func TestRepoSettingsCarriesCleanup(t *testing.T) {
	t.Parallel()

	fg := &fakeGit{rootCommitSHA: reposRootCommit}
	id := reposKeyOf(t)
	st := auditStore(t)
	seedOneRepos(t, st, fmt.Sprintf(`{%q:{"name":"shop","cleanup":"make clean","cleanup_after":"both"}}`, id))
	rt := newTestRuntime(t, fg)
	rt.Config = st

	set, err := RepoSettingsFor(context.Background(), rt, "/repo")
	if err != nil {
		t.Fatalf("RepoSettingsFor: %v", err)
	}
	want := RepoSettings{Key: id, Name: "shop", Cleanup: "make clean", CleanupAfter: "both"}
	if set != want {
		t.Errorf("RepoSettingsFor = %+v, want %+v", set, want)
	}
}

// TestResolveCleanupPrefersFlagOverRepo pins the three living tiers with no
// policy behind them: an explicit --cleanup is used as given, an unset flag
// takes the repository's own cleanup, and a tree with no settings takes no
// cleanup. The after word resolves beside the command with the same
// precedence, defaulting to chain. Swapping the flag and repo tiers, or
// falling back to a policy, is the mutation this test catches.
func TestResolveCleanupPrefersFlagOverRepo(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		cleanup, after   string
		noCleanup        bool
		repo             RepoSettings
		cmd, source, aft string
	}{
		{"the flag wins over the repo", "make tidy", "", false, RepoSettings{Cleanup: "make clean", CleanupAfter: "round"}, "make tidy", "--cleanup", "round"},
		{"the flag after wins over the repo after", "", "both", false, RepoSettings{Cleanup: "make clean", CleanupAfter: "round"}, "make clean", resolve.GateSourceRepo, "both"},
		{"the repo beats empty", "", "", false, RepoSettings{Cleanup: "make clean", CleanupAfter: "round"}, "make clean", resolve.GateSourceRepo, "round"},
		{"the repo after beats empty", "make tidy", "", false, RepoSettings{CleanupAfter: "round"}, "make tidy", "--cleanup", "round"},
		{"empty after reads chain", "", "", false, RepoSettings{Cleanup: "make clean"}, "make clean", resolve.GateSourceRepo, "chain"},
		{"none when the repo sets nothing", "", "", false, RepoSettings{}, "", "", "chain"},
		{"no-cleanup beats the flag", "make tidy", "", true, RepoSettings{Cleanup: "make clean", CleanupAfter: "round"}, "", "", "round"},
		{"no-cleanup beats the repo", "", "", true, RepoSettings{Cleanup: "make clean", CleanupAfter: "round"}, "", "", "round"},
	}
	for _, tc := range cases {
		got, err := resolveCleanupFor(tc.cleanup, tc.noCleanup, tc.after, tc.repo)
		if err != nil {
			t.Errorf("%s: resolveCleanupFor = %v, want no error", tc.name, err)
			continue
		}
		if got.Command != tc.cmd || got.Source != tc.source || got.After != tc.aft {
			t.Errorf("%s: resolveCleanupFor = %+v, want {%q %q %q}", tc.name, got, tc.cmd, tc.source, tc.aft)
		}
	}
}

// TestResolveCleanupRefusesABadAfter pins the refusal: an after word outside
// round, chain or both is refused naming the want, whether it came from the
// flag or the repository. Accepting it is the mutation this test catches.
func TestResolveCleanupRefusesABadAfter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		cleanup, after string
		repo           RepoSettings
	}{
		{"a bad flag after", "make clean", "weekly", RepoSettings{}},
		{"a bad repo after", "", "", RepoSettings{Cleanup: "make clean", CleanupAfter: "weekly"}},
	} {
		_, err := resolveCleanupFor(tc.cleanup, false, tc.after, tc.repo)
		if err == nil {
			t.Errorf("%s: resolveCleanupFor = nil error, want a refusal", tc.name)
			continue
		}
		for _, want := range []string{`cleanup_after is "weekly"`, "round, chain or both"} {
			if got := err.Error(); !strings.Contains(got, want) {
				t.Errorf("%s: error = %q, want it to name %q", tc.name, got, want)
			}
		}
	}
}

// TestCleanupLineNamesTheSource pins the three renderings the CLI prints: the
// cleanup line with each tier's parenthetical, and the bare form a source
// with no word renders.
func TestCleanupLineNamesTheSource(t *testing.T) {
	t.Parallel()

	cases := []struct{ cmd, source, want string }{
		{"make clean", "--cleanup", "cleanup: make clean (--cleanup)"},
		{"make clean", resolve.GateSourceRepo, "cleanup: make clean (repo setting)"},
		{"", resolve.GateSourceRepo, "cleanup: none"},
		{"make clean", "", "cleanup: make clean"},
	}
	for _, tc := range cases {
		if got := CleanupLine(tc.cmd, tc.source); got != tc.want {
			t.Errorf("CleanupLine(%q, %q) = %q, want %q", tc.cmd, tc.source, got, tc.want)
		}
	}
}

// TestCleanupReportLineAddsTheWhen pins the start line's cleanup rendering:
// the cleanup line with the when word bracketed behind it, and the bare line
// when no cleanup runs. Dropping the when word is the mutation this test
// catches.
func TestCleanupReportLineAddsTheWhen(t *testing.T) {
	t.Parallel()

	cases := []struct{ cmd, source, after, want string }{
		{"make clean", "--cleanup", "both", "cleanup: make clean (--cleanup) [both]"},
		{"make clean", resolve.GateSourceRepo, "chain", "cleanup: make clean (repo setting) [chain]"},
		{"make clean", "", "", "cleanup: make clean"},
		{"", "", "", "cleanup: none"},
		{"", resolve.GateSourceRepo, "chain", "cleanup: none"},
	}
	for _, tc := range cases {
		if got := CleanupReportLine(tc.cmd, tc.source, tc.after); got != tc.want {
			t.Errorf("CleanupReportLine(%q, %q, %q) = %q, want %q",
				tc.cmd, tc.source, tc.after, got, tc.want)
		}
	}
}

// TestGateLineNamesTheSource pins all five renderings the CLI prints: the
// gate line with each tier's parenthetical, the bare form a source with no
// word renders (the binding's stored command) and the chain's own check line.
// Printing the command with no source, or always with the policy tier, is the
// mutation this test catches.
func TestGateLineNamesTheSource(t *testing.T) {
	t.Parallel()

	cases := []struct{ cmd, source, want string }{
		{"make check", resolve.GateSourceFlag, "gate: make check (--gate)"},
		{"make check", resolve.GateSourceRepo, "gate: make check (repo setting)"},
		{"make check", resolve.GateSourcePolicy, "gate: make check (policy.gate.default)"},
		{"make check", resolve.GateSourceBinding, "gate: make check (binding)"},
		{"", resolve.GateSourcePolicy, "gate: none"},
		{"make check", "", "gate: make check"},
	}
	for _, tc := range cases {
		if got := GateLine(tc.cmd, tc.source); got != tc.want {
			t.Errorf("GateLine(%q, %q) = %q, want %q", tc.cmd, tc.source, got, tc.want)
		}
	}
	if got := CheckLine("make check", resolve.GateSourceRepo); got != "check: make check (repo setting)" {
		t.Errorf("CheckLine = %q, want check: make check (repo setting)", got)
	}
}

// gitOfDirs answers RepoFacts for the directories it names, and for no other.
type gitOfDirs struct {
	*fakeGit
	origins map[string]string
}

func (g gitOfDirs) RepoFacts(_ context.Context, dir string) (originURL, commonDir string, err error) {
	origin, ok := g.origins[dir]
	if !ok {
		return "", "", git.ErrNotRepo
	}
	return origin, dir + "/.git", nil
}

// roundsIn counts the rounds the history shows for a repository.
func roundsIn(t *testing.T, rt Runtime, url string) int {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	rows, err := d.Query(db.Filter{Repo: url})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	return len(rows)
}

// TestASendFindsTheRepositoryTheBindCouldNotName pins a binding that was made while git
// could not name its repository: the next send asks again, in the tree and then in the
// checkout the tree was cut from, and the history of the repository has its rounds.
func TestASendFindsTheRepositoryTheBindCouldNotName(t *testing.T) {
	t.Parallel()

	const origin, url = "git@github.com:o/r.git", "https://github.com/o/r"
	for name, c := range map[string]struct {
		checkout string
		origins  map[string]string
		want     *store.RepoRef
	}{
		"in its tree":                {"/src", map[string]string{"/repo": origin, "/src": "git@github.com:o/src.git"}, &store.RepoRef{OriginURL: url, CommonDir: "/repo/.git"}},
		"in the checkout it is from": {"/src", map[string]string{"/src": origin}, &store.RepoRef{OriginURL: url, CommonDir: "/src/.git"}},
		"nowhere":                    {"/src", nil, nil},
		// Git answers for no directory with the one this process runs in.
		"not where relevo runs": {"", map[string]string{"": origin}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rt, b := seedBound(t)
			b.Repo = c.checkout
			if err := rt.Store.Save(b); err != nil {
				t.Fatalf("Save: %v", err)
			}
			rt.Git = gitOfDirs{&fakeGit{}, c.origins}
			if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "x"), SendOptions{}); err != nil {
				t.Fatalf("Send: %v", err)
			}

			got, err := rt.Store.Load("webshop")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if !reflect.DeepEqual(got.RepoRef, c.want) {
				t.Errorf("RepoRef = %+v, want %+v", got.RepoRef, c.want)
			}
			want := 0
			if c.want != nil {
				want = 1
			}
			if n := roundsIn(t, rt, url); n != want {
				t.Errorf("the repository has %d rounds, want %d", n, want)
			}
		})
	}
}

// TestARemoteSendFindsTheRepository pins the same for a binding whose rounds run on a
// server: its repository is on this machine, and the history here is by that.
func TestARemoteSendFindsTheRepository(t *testing.T) {
	t.Parallel()

	rt := newRuntime(t)
	var shipped bool
	rt.RemoteSend.Send = func(context.Context, Runtime, store.Binding, []byte, string, string, bool) (SendResult, error) {
		shipped = true
		return SendResult{}, nil
	}
	rt.Remote, rt.Transport = &fakeRemote{}, &fakeTransport{}
	rt.Git = gitOfDirs{&fakeGit{refSHA: map[string]string{"refs/heads/relevo/api": reposRootCommit}},
		map[string]string{"/repo": "git@github.com:o/r.git"}}
	if err := rt.Store.Save(store.Binding{
		Name: "api", CWD: "/repo", Repo: "/repo", Branch: "relevo/api", Round: 1, State: store.StateActive,
		Builder: store.Endpoint{Mode: store.ModeRemote, Server: "zen"},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if _, err := Send(context.Background(), rt, "api", writePlan(t, "x"), SendOptions{}); err != nil || !shipped {
		t.Fatalf("Send: %v, shipped %v", err, shipped)
	}
	got, err := rt.Store.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := (&store.RepoRef{OriginURL: "https://github.com/o/r", CommonDir: "/repo/.git"}); !reflect.DeepEqual(got.RepoRef, want) {
		t.Errorf("RepoRef = %+v, want %+v", got.RepoRef, want)
	}
}

// TestAChainRoundFindsTheRepository pins the same for a chain's member, whose rounds the
// chain sends.
func TestAChainRoundFindsTheRepository(t *testing.T) {
	t.Parallel()

	rt, fg := chainRuntime(t)
	fg.repoFactsErr = git.ErrGitUnavailable
	startedChain(t, rt, ChainOptions{})
	fg.repoFactsErr, fg.repoFactsOrigin, fg.repoFactsCommonDir = nil, "git@github.com:o/r.git", "/repo/.git"

	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		m, err := tx.Load("shop-rev")
		if err != nil {
			return err
		}
		if m.RepoRef != nil {
			t.Fatalf("RepoRef = %+v before the round, want none", m.RepoRef)
		}
		_, err = sendChainRound(context.Background(), rt, tx, m, "review the round")
		return err
	}); err != nil {
		t.Fatalf("sendChainRound: %v", err)
	}
	if n := roundsIn(t, rt, "https://github.com/o/r"); n != 1 {
		t.Errorf("the repository has %d rounds, want the member's one", n)
	}
}

// TestMissingRepoLeavesABindingThatHasOne pins whom a send does not ask about: a binding
// that names its repository, also when it was given it since the caller read it, one that
// is gone, also when another has its name now, and a served one, which is filed under the
// server's bare repository.
func TestMissingRepoLeavesABindingThatHasOne(t *testing.T) {
	t.Parallel()

	rt, stale := seedBound(t)
	fg := &fakeGit{repoFactsOrigin: "git@github.com:o/other.git"}
	rt.Git = fg
	own := stale
	own.RepoRef = &store.RepoRef{OriginURL: "https://github.com/o/r", CommonDir: "/repo/.git"}
	if err := rt.Store.Save(own); err != nil {
		t.Fatalf("Save: %v", err)
	}

	served := stale
	served.Serve = &store.ServeFacts{BareRepo: "/srv/r.git"}
	for _, b := range []store.Binding{own, served} {
		if ref := missingRepo(context.Background(), rt, b); ref != nil {
			t.Errorf("missingRepo = %+v, want none asked for", ref)
		}
	}
	if len(fg.repoFactsCalls) != 0 {
		t.Errorf("git was asked about %v", fg.repoFactsCalls)
	}

	recordMissingRepo(context.Background(), rt, stale)
	if got, err := rt.Store.Load("webshop"); err != nil || !reflect.DeepEqual(got.RepoRef, own.RepoRef) {
		t.Errorf("RepoRef = %+v (%v), want the one it was given", got.RepoRef, err)
	}

	other := stale
	other.Name, other.CWD = "reused", "/elsewhere"
	if err := rt.Store.Save(other); err != nil {
		t.Fatalf("Save: %v", err)
	}
	before := other
	before.CWD = "/repo"
	recordMissingRepo(context.Background(), rt, before)
	if got, err := rt.Store.Load("reused"); err != nil || got.RepoRef != nil {
		t.Errorf("RepoRef = %+v (%v), want none of the binding that had the name before", got.RepoRef, err)
	}

	gone := stale
	gone.Name = "gone"
	recordMissingRepo(context.Background(), rt, gone)
	if _, err := rt.Store.Load("gone"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Load = %v, want a binding that is gone to stay gone", err)
	}
}
