package relevo

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// setChainSettings puts in c what shapes the chain, and beside it what the rounds of
// every actor it can reach run with. They are two columns because the other machines
// get the first one: the rounds' settings hold this machine's agents and commands.
func setChainSettings(c *db.ChainRow, set chain.Settings, rounds remote.ChainRoundSettings) error {
	body, err := json.Marshal(set)
	if err != nil {
		return fmt.Errorf("encode chain %s settings: %w", c.Name, err)
	}
	var own []byte
	if len(rounds) > 0 {
		if own, err = json.Marshal(rounds); err != nil {
			return fmt.Errorf("encode chain %s settings of its rounds: %w", c.Name, err)
		}
	}
	c.SettingsJSON, c.RoundSettingsJSON = body, own
	return nil
}

// ChainRounds is what c's rounds run with, nil when none was stored: a relevo that kept
// none stored it.
func ChainRounds(c db.ChainRow) (remote.ChainRoundSettings, error) {
	if len(c.RoundSettingsJSON) == 0 {
		return nil, nil
	}
	var rounds remote.ChainRoundSettings
	if err := json.Unmarshal(c.RoundSettingsJSON, &rounds); err != nil {
		return nil, fmt.Errorf("chain %s settings: %w", c.Name, err)
	}
	return rounds, nil
}

// buildChainRounds is what every actor def can reach runs with, as this
// machine's config says now. named is the candidate a person named for an actor
// in this call, kept the one a member was pinned to before; either is tried
// first. A kept one that is gone is not an error.
func buildChainRounds(rt Runtime, def workflow.Definition, named, kept map[string]string) (remote.ChainRoundSettings, error) {
	cfg, err := loadRoundConfig(rt)
	if err != nil {
		return nil, err
	}
	out := remote.ChainRoundSettings{}
	for _, actor := range workflow.UsedActors(def) {
		b := store.Binding{Role: resolve.NormRole(actor), BuilderCandidate: kept[actor], BuilderPinned: kept[actor] != ""}
		token := named[actor]
		if token != "" {
			res, err := resolve.ResolveRole(cfg.registry, cfg.candidates, nil, token, b.WriterRole())
			if err != nil {
				return nil, err
			}
			token = res.Token()
		}
		if out[actor], err = cfg.settings(b, token); err != nil {
			return nil, err
		}
	}
	// Built once here, so a chain whose settings cannot be used is refused
	// before anything exists and not at a step late in it.
	if _, err := rt.withChainRounds(out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkRoundsToSend refuses settings a server would refuse, or that name a
// directory of this machine. own are the directories besides the home; the
// repositories they are in count too.
func checkRoundsToSend(rounds remote.ChainRoundSettings, own ...string) error {
	if err := rounds.Validate(); err != nil {
		return fmt.Errorf("%w; nothing was sent", err)
	}
	for _, actor := range slices.Sorted(maps.Keys(rounds)) {
		if err := refuseOwnPaths(rounds[actor], own); err != nil {
			return fmt.Errorf("actor %s: %w", actor, err)
		}
	}
	body, err := json.Marshal(rounds)
	if err != nil {
		return err
	}
	if len(body) > remote.MaxChainSettingsBytes {
		return fmt.Errorf("%w: %d bytes for the chain, over the %d cap; nothing was sent", remote.ErrBadSettings, len(body), remote.MaxChainSettingsBytes)
	}
	return nil
}

// checkWorkflowToSend refuses the workflow of a start or the params of a resume
// when it names this machine's home directory, one of own or its repository: the
// check and the cleanup command are in it and not in the settings.
func checkWorkflowToSend(sent any, own ...string) error {
	texts, err := plainTexts(sent)
	if err != nil {
		return err
	}
	if namesOwnDir(texts, own) {
		return errors.New("the chain's workflow names a directory of this machine, which is never sent to a server: look in the check, the cleanup command and the params; nothing was sent")
	}
	return nil
}

// checkBudgetsToSend refuses a budget a server would refuse, naming what holds it
// here: the server sees the value alone. params are the --param values, and
// corrections and regate the flags, nil when not given.
func checkBudgetsToSend(param func(name string) string, params map[string]string, corrections, regate *int) error {
	name, highest := remote.ChainBudgetOver(param)
	if name == "" {
		return nil
	}
	flag, given, key := "--max-corrections", corrections != nil, "chain.max_corrections"
	if name == "regate" {
		flag, given, key = "--regate", regate != nil, "gate.regate"
	}
	from := "policy " + key
	if _, ok := params[name]; ok {
		from = "--param " + name
	} else if given {
		from = flag
	}
	return refusal.New("%s is %s, and a server takes 0 to %d for a chain; nothing was sent", from, param(name), highest)
}

// checkRoundsCover refuses rounds that are not exactly the actors def can reach:
// one that is missing would be found at its step, and one too many would be
// stored unused.
func checkRoundsCover(def workflow.Definition, rounds remote.ChainRoundSettings) error {
	used := workflow.UsedActors(def)
	for _, actor := range used {
		if _, ok := rounds[actor]; !ok {
			return refusal.Classed(resolve.ErrUnknownRole, fmt.Sprintf("the chain can reach actor %q, and no settings of it were sent", actor))
		}
	}
	for _, actor := range slices.Sorted(maps.Keys(rounds)) {
		if !slices.Contains(used, actor) {
			return refusal.New("settings of actor %.64q were sent, and the chain never runs it", actor)
		}
	}
	return nil
}

// withChainRounds is rt for a chain that runs with rounds: its registry knows
// every actor of the chain, and forRound narrows it to one member's own
// candidates, logins and agents. Every send goes through forRound, because the
// runtime at hand is narrowed to the member that just closed.
func (rt Runtime) withChainRounds(rounds remote.ChainRoundSettings) (Runtime, error) {
	if rt.LimitSettings != nil {
		// What is stored stays as it was sent, so a limit lowered while the chain
		// runs holds from its next round.
		limited := make(remote.ChainRoundSettings, len(rounds))
		for actor, s := range rounds {
			limited[actor] = rt.LimitSettings(rt, s)
		}
		rounds = limited
	}
	set, err := rounds.Together().CandidateSet()
	if err != nil {
		return rt, err
	}
	// The host's own limit is checked where a tier is used, against the live
	// policy: a limit lowered later must refuse a launch, not the settings.
	reg, err := rounds.Registry(set, harness.TierYolo)
	if err != nil {
		return rt, err
	}
	narrow := rt.WithSettings
	if narrow == nil {
		narrow = localSettings
	}
	base := rt
	var forRound func(Runtime, store.Binding) Runtime
	forRound = func(_ Runtime, b store.Binding) Runtime {
		s, ok := rounds[b.WriterRole()]
		err := fmt.Errorf("it has none of actor %s", b.WriterRole())
		var out Runtime
		if ok {
			out, err = narrow(base, s)
		}
		if err != nil {
			out = unusableChain(base, err)
		}
		out.Registry, out.ForRound = reg, forRound
		out.RoundOutput = func(actor, definition string) string { return roundOutput(rounds[actor], actor, definition) }
		return out
	}
	rt.Registry, rt.ForRound = reg, forRound
	return rt, nil
}

// roundOutput is the output label of s's agent.
func roundOutput(s remote.RoundSettings, actor, definition string) string {
	agents := make(map[string]roles.AgentEntry, len(s.Agents))
	for name, a := range s.Agents {
		agents[name] = a.Entry
	}
	return ActorOutput(map[string]roles.Actor{actor: s.ActorDef}, agents, actor, definition)
}

// unusableChain is rt without any candidate: a chain whose settings cannot be
// used stops, and never runs with the host's own.
func unusableChain(rt Runtime, why error) Runtime {
	rt.Candidates = candidate.UnusableSet(fmt.Sprintf("the chain cannot run with the settings it has: %v; resume it to give it the current ones", why))
	return rt
}

// ChainWithoutSettings is rt for a member of a chain that an earlier relevo
// started on this host for another machine and that has no settings: the host's
// own are not that machine's, so the chain stops and asks to be resumed.
func ChainWithoutSettings(rt Runtime) Runtime {
	return unusableChain(rt, errors.New("an earlier relevo started it without any"))
}

// ChainRuntime is rt as b's rounds see it when b is a member of a chain with
// settings of its own: what the chain started or was last resumed with, whatever
// the host's config says now. ok is false when b is in no such chain, and with
// running also when its chain is not running: what a person sends to a member
// meanwhile is a round of its own.
func ChainRuntime(rt Runtime, b store.Binding, running bool) (narrowed Runtime, ok bool) {
	if rt.Store == nil || b.Name == "" {
		return rt, false
	}
	c, err := rt.Store.ChainByMember(b.Name)
	if errors.Is(err, store.ErrNotFound) {
		return rt, false
	}
	if err == nil && (chain.OnServer(c) || (running && c.Status != string(chain.StatusRunning))) {
		return rt, false
	}
	var rounds remote.ChainRoundSettings
	if err == nil {
		rounds, err = ChainRounds(c)
	}
	if err == nil && rounds == nil {
		return rt, false
	}
	if err == nil {
		narrowed, err = rt.withChainRounds(rounds)
	}
	if err != nil {
		slog.Error("stored chain settings unusable; the member has no candidates", "binding", b.Name, "err", err)
		return unusableChain(rt, err), true
	}
	return narrowed.forRound(b), true
}

// chainMemberSettings is what b's next round is sent with when b is a member of
// a running chain that has settings of its own.
func chainMemberSettings(rt Runtime, b store.Binding) (remote.RoundSettings, bool, error) {
	c, err := rt.Store.ChainByMember(b.Name)
	if errors.Is(err, store.ErrNotFound) {
		return remote.RoundSettings{}, false, nil
	}
	if err != nil {
		return remote.RoundSettings{}, false, err
	}
	if chain.OnServer(c) || c.Status != string(chain.StatusRunning) {
		return remote.RoundSettings{}, false, nil
	}
	rounds, err := ChainRounds(c)
	if err != nil || rounds == nil {
		return remote.RoundSettings{}, false, err
	}
	s, ok := rounds[b.WriterRole()]
	if !ok {
		return s, false, fmt.Errorf("chain %s has no settings of actor %s; resume it to give it the current ones", c.Name, b.WriterRole())
	}
	return s, true, nil
}
