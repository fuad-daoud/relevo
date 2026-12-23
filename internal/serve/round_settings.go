package serve

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
)

// upgradeSender is the one sentence a machine that sends rounds without their
// settings gets.
const upgradeSender = "this server runs a round with the settings sent beside it; upgrade relevo on the machine that sends the round"

// upgradeChainSender is what a machine that sends a chain without its settings
// gets.
const upgradeChainSender = "this server runs a chain with the settings sent beside it; upgrade relevo on the machine that sends the chain"

// ServerLimits is what this server decides about a round whatever was sent.
type ServerLimits struct {
	// MaxTier is the highest permission tier; a round above it runs at it.
	MaxTier harness.Tier
}

// validateRoundSettings refuses settings this server would not run. It is
// called before anything about the round is stored.
func validateRoundSettings(s remote.RoundSettings, limits ServerLimits) error {
	if err := s.Validate(); err != nil {
		return err
	}
	set, err := s.CandidateSet()
	if err != nil {
		return err
	}
	reg, err := s.Registry(set, harness.TierYolo)
	if err != nil {
		return err
	}
	if shape, err := resolve.ActorShape(reg, s.Actor); err == nil && shape == store.ShapeReader && limits.MaxTier.Rank() < harness.TierEdit.Rank() {
		return fmt.Errorf("a reader actor needs tier edit, and this server's highest is %s: %w", limits.MaxTier, resolve.ErrTierAboveMax)
	}
	return nil
}

// lowerTier is tier, or the server's highest when it is above that, with the
// sentence that says so.
func lowerTier(tier string, limits ServerLimits) (string, string) {
	t, err := harness.ParseTier(tier)
	if err != nil || !t.Above(limits.MaxTier) {
		return tier, ""
	}
	return string(limits.MaxTier), fmt.Sprintf("tier %s is above this server's highest, so the round runs at %s", t, limits.MaxTier)
}

// lowerTiers lowers every tier of s and returns the sentence for the answer, ""
// when nothing the round runs at changed.
func lowerTiers(s *remote.RoundSettings, limits ServerLimits) string {
	var note string
	s.ActorDef.Tier, note = lowerTier(s.ActorDef.Tier, limits)
	for i := range s.Candidates {
		s.Candidates[i].Tier, _ = lowerTier(s.Candidates[i].Tier, limits)
	}
	return note
}

// checkChainSettings refuses settings this server would not run, for every actor
// of a chain, and returns the sentences that say which tiers it lowers. The
// settings are stored as sent and lowered where they are used.
func checkChainSettings(rounds remote.ChainRoundSettings, limits ServerLimits) (string, error) {
	if err := rounds.Validate(); err != nil {
		return "", err
	}
	var notes []string
	for _, actor := range slices.Sorted(maps.Keys(rounds)) {
		if err := validateRoundSettings(rounds[actor], limits); err != nil {
			return "", fmt.Errorf("actor %s: %w", actor, err)
		}
		if _, note := lowerTier(rounds[actor].ActorDef.Tier, limits); note != "" {
			notes = append(notes, "actor "+actor+": "+note)
		}
	}
	return strings.Join(notes, "; "), nil
}

// limitSettings is settings held to rt's highest tier, leaving what was passed
// alone.
func limitSettings(rt relevo.Runtime, settings remote.RoundSettings) remote.RoundSettings {
	settings.Candidates = slices.Clone(settings.Candidates)
	lowerTiers(&settings, ServerLimits{MaxTier: rt.Policy.MaxTierOrDefault()})
	return settings
}

// roundTerms is what the engine settles a round with.
func roundTerms(s remote.RoundSettings) relevo.RoundTerms {
	tier := harness.TierHarness
	if t, err := harness.ParseTier(s.ActorDef.Tier); err == nil {
		tier = t
	}
	return relevo.RoundTerms{Actor: s.Actor, Tier: tier, Check: s.Check, TimeoutMS: s.TimeoutMS, Repairs: s.Repairs}
}

// settingsPath is where a round's settings are kept beside its other files.
func settingsPath(st *store.Store, name string, round int) string {
	return filepath.Join(st.Dir(name), fmt.Sprintf("%03d-settings.json", round))
}

// settingsCache keeps the settings each binding's newest round runs with. Every
// poll and every admission asks for them, and only this process writes them.
type settingsCache struct {
	mu   sync.Mutex
	seen map[string]cachedSettings // by binding directory
	// drops counts the calls of drop. A reader that started before one may hold
	// what the file said before it was replaced.
	drops uint64
}

type cachedSettings struct {
	round    int // the binding's round the answer was found for
	settings *remote.RoundSettings
}

// get also returns the count of drops a caller that finds nothing hands to put
// with what it then reads.
func (c *settingsCache) get(dir string, round int) (s *remote.RoundSettings, drops uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	got, ok := c.seen[dir]
	return got.settings, c.drops, ok && got.round == round
}

// put keeps s unless something was dropped since drops was taken.
func (c *settingsCache) put(dir string, round int, s *remote.RoundSettings, drops uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drops != drops {
		return
	}
	if c.seen == nil {
		c.seen = map[string]cachedSettings{}
	}
	c.seen[dir] = cachedSettings{round: round, settings: s}
}

func (c *settingsCache) drop(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drops++
	delete(c.seen, dir)
}

// storeSettings writes a round's settings beside its other files.
func (s *Server) storeSettings(st *store.Store, name string, round int, settings remote.RoundSettings) error {
	body, err := roles.Encode(settings)
	if err != nil {
		return err
	}
	if err := replaceSettings(st.Dir(name), filepath.Base(settingsPath(st, name, round)), body); err != nil {
		return fmt.Errorf("store the round's settings: %w", err)
	}
	// After the write, so that whoever read the old file is too late to keep it.
	s.settings.drop(st.Dir(name))
	return nil
}

// replaceSettings writes file below dir whole or not at all: half a file would
// leave the round without candidates. A runner can write in dir, so it goes
// through a root opened there and a link planted at either name is not followed.
func replaceSettings(dir, file string, body []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tmp := file + ".tmp"
	if err := root.RemoveAll(tmp); err != nil {
		return err
	}
	err = relevo.WriteNewFile(root, tmp, body)
	if err == nil {
		err = root.Rename(tmp, file)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// errNoSettings is a served round without anything to run with.
var errNoSettings = errors.New("this server has no settings of it")

// loadSettings returns the settings b's round runs with, held to limits: the
// newest stored at or before it, because a repair round opens here with no
// request of its own. Nil without an error means none were ever sent. They are
// kept as stored and lowered on each call, so a limit lowered while the round is
// open holds from its next start.
func (s *Server) loadSettings(st *store.Store, b store.Binding, limits ServerLimits) (*remote.RoundSettings, error) {
	dir := st.Dir(b.Name)
	stored, drops, ok := s.settings.get(dir, b.Round)
	if !ok {
		var err error
		if stored, err = readStoredSettings(st, b); err != nil {
			return nil, err
		}
		s.settings.put(dir, b.Round, stored, drops)
	}
	if stored == nil {
		return nil, nil
	}
	settings := *stored
	settings.Candidates = slices.Clone(stored.Candidates)
	lowerTiers(&settings, limits)
	return &settings, nil
}

func readStoredSettings(st *store.Store, b store.Binding) (*remote.RoundSettings, error) {
	for round := b.Round; round > 0; round-- {
		body, err := st.ReadFile(settingsPath(st, b.Name, round))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, relevo.WithoutPath(err)
		}
		// Checked again: a runner can write where the file is.
		settings, err := remote.ParseRoundSettings(body)
		if err != nil {
			return nil, err
		}
		if err := settings.Validate(); err != nil {
			return nil, err
		}
		return &settings, nil
	}
	return nil, nil
}

// roundRuntime is the runtime b's rounds run with: the candidates, the actor,
// the agents and the login names that came with the round, under this server's
// policy. Without readable settings it has no candidates at all, never this
// server's: those are another owner's choice. Its set then says why, for the
// halt the round ends in. A running chain's member runs with the chain's
// settings; once the chain stopped, a round sent to the member brings its own.
func (s *Server) roundRuntime(rt relevo.Runtime, b store.Binding) relevo.Runtime {
	rt.ForRound = nil
	if narrowed, ok := relevo.ChainRuntime(rt, b, true); ok {
		return narrowed
	}
	settings, err := s.loadSettings(rt.Store, b, ServerLimits{MaxTier: rt.Policy.MaxTierOrDefault()})
	if err == nil && settings == nil {
		if narrowed, ok := relevo.ChainRuntime(rt, b, false); ok {
			return narrowed
		}
		if _, merr := rt.Store.ChainByMember(b.Name); merr == nil {
			return relevo.ChainWithoutSettings(rt)
		}
		err = errNoSettings
	}
	if err == nil {
		var narrowed relevo.Runtime
		if narrowed, err = s.runtimeWith(rt, *settings); err == nil {
			return narrowed
		}
	}
	// A binding that never ran a round has none yet, and nothing is wrong.
	if !errors.Is(err, errNoSettings) {
		slog.Error("stored round settings unusable; the round has no candidates", "binding", b.Name, "round", b.Round, "err", err)
	}
	rt.Candidates = candidate.UnusableSet(fmt.Sprintf("the round cannot run with what was sent with it: %v; send it again", err))
	return rt
}

// registryFor is the registry that says what b's rounds do.
func (s *Server) registryFor(st *store.Store, reg *roles.Registry, b store.Binding) *roles.Registry {
	return s.roundRuntime(relevo.Runtime{Store: st, Registry: reg, Policy: s.live().Policy}, b).Registry
}

// runtimeWith is rt running with settings.
func (s *Server) runtimeWith(rt relevo.Runtime, settings remote.RoundSettings) (relevo.Runtime, error) {
	set, err := settings.CandidateSet()
	if err != nil {
		return rt, err
	}
	reg, err := settings.Registry(set, rt.Policy.MaxTierOrDefault())
	if err != nil {
		return rt, err
	}
	rt.ForRound = nil
	rt.Candidates, rt.Registry = set, reg
	// The server's order and tiers per actor are its own rounds' business.
	rt.Policy.Order, rt.Policy.Tier = nil, nil
	// What is installed in a harness's home does not matter: the round brings
	// its agents.
	rt.Roles = nil
	logins := rt.Accounts
	rt.Accounts = relevo.LoginsFor(settings, logins)
	rt.NotesTravel = true
	rt.LoginSent = func(token, login string) bool {
		ref, err := candidate.ParseRef(token)
		return err == nil && slices.Contains(settings.Logins[remote.LoginPool(ref.Harness, ref.Provider)], login)
	}
	rt.RoundAgents = func(b store.Binding, kind string, role harness.RoleSpec, write bool) (*harness.RoundAgents, error) {
		return relevo.PlanRoundAgents(settings, rt.Store.Dir(b.Name), b.Round, kind, role, write)
	}
	probe := rt
	rt.CannotRun = func(c candidate.Candidate) string {
		return s.cannotRun(probe, settings, logins, c)
	}
	return rt, nil
}

// cannotRun says why this server cannot run c for a round, "" when it can. The
// text goes into the round's log and to its owner.
func (s *Server) cannotRun(rt relevo.Runtime, settings remote.RoundSettings, have account.Set, c candidate.Candidate) string {
	if !s.harnessInstalled(c.Harness) {
		return c.Harness + " is not installed on this server"
	}
	pool := remote.LoginPool(c.Harness, c.Provider)
	if names, ok := settings.Logins[pool]; ok && len(rt.Accounts.Pool(account.Kind(c.Harness), c.Provider)) == 0 {
		return fmt.Sprintf("this server has no %s login named %s", c.Harness, joinOr(names))
	}
	actor := store.Binding{Role: resolve.NormRole(settings.Actor)}.WriterRole()
	role, err := rt.RoleRegistry().Spec(actor, c.Harness)
	if err != nil {
		return err.Error()
	}
	if _, err := relevo.PlanRoundAgents(settings, "/", 0, c.Harness, role, false); err != nil {
		return err.Error()
	}
	if _, err := relevo.RenderServedTier(rt, actor, c.Ref().String(), c.Harness, roundTerms(settings).Tier); err != nil {
		return err.Error()
	}
	return ""
}

func joinOr(names []string) string {
	out := names[0]
	for _, n := range names[1:] {
		out += " or " + n
	}
	return out
}

// harnessInstalled answers from the configured probe; without one every harness
// counts as installed and a missing one fails at its start.
func (s *Server) harnessInstalled(kind string) bool {
	return s.cfg.HarnessInstalled == nil || s.cfg.HarnessInstalled(kind)
}

func (s *Server) installedHarnesses() []string {
	var out []string
	for _, h := range harness.All() {
		if s.harnessInstalled(h.Kind) {
			out = append(out, h.Kind)
		}
	}
	return out
}

// loginNames is the server's logins as a client may see them: the harness and
// the name, never where the login is kept.
func loginNames(accounts account.Set) []remote.ServerLogin {
	var out []remote.ServerLogin
	for _, a := range accounts {
		out = append(out, remote.ServerLogin{Harness: string(a.Harness), Name: a.Name})
	}
	return out
}
