package relevo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/agentsrc"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
)

// roundConfig is the part of this machine's config a round's settings are made
// from.
type roundConfig struct {
	candidates *candidate.Set
	registry   *roles.Registry
	accounts   account.Set
	agents     map[string]config.AgentEntryDoc
	actors     map[string]roles.Actor
}

// loadRoundConfig reads the config now, so a round runs with an edit made since
// this process started.
func loadRoundConfig(rt Runtime) (roundConfig, error) {
	c := roundConfig{candidates: rt.Candidates, registry: rt.RoleRegistry(), accounts: rt.Accounts}
	if rt.Config == nil {
		return c, nil
	}
	l, err := rt.Config.Load()
	if err != nil {
		return c, err
	}
	c = roundConfig{candidates: l.Candidates, registry: l.Registry, accounts: l.Accounts, actors: l.Actors}
	body, ok, err := rt.Config.Body(config.Agents)
	if err != nil || !ok {
		return c, err
	}
	var items map[string]json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		return c, fmt.Errorf("agents section: %w", err)
	}
	c.agents = make(map[string]config.AgentEntryDoc, len(items))
	for name, item := range items {
		if c.agents[name], err = config.ParseAgentEntryDoc(name, item); err != nil {
			return c, err
		}
	}
	return c, nil
}

// BuildRoundSettings is everything b's next round runs with, as this machine's
// config says now; a member of a running chain runs with what the chain stored
// at its start. builder names the candidate to send first, "" for the one b is
// pinned to, if any.
func BuildRoundSettings(rt Runtime, b store.Binding, builder string) (remote.RoundSettings, error) {
	s, ok, err := chainMemberSettings(rt, b)
	if !ok && err == nil {
		var cfg roundConfig
		if cfg, err = loadRoundConfig(rt); err != nil {
			return remote.RoundSettings{}, err
		}
		s, err = cfg.settings(b, builder)
	}
	if err != nil {
		return remote.RoundSettings{}, err
	}
	s.TimeoutMS = b.RoundTimeoutMS
	if b.Shape != store.ShapeReader {
		s.Check, s.Repairs = b.Gate, b.Regate
	}
	if b.Tier != "" {
		s.ActorDef.Tier = b.Tier
	}
	return s, nil
}

// settings is what b's actor runs with: its candidates, its definition and its
// agents.
func (c roundConfig) settings(b store.Binding, builder string) (remote.RoundSettings, error) {
	role, ok := c.registry.Role(b.WriterRole())
	if !ok {
		return remote.RoundSettings{}, fmt.Errorf("actor %q is not in this machine's config: %w", b.WriterRole(), resolve.ErrUnknownRole)
	}
	s := remote.RoundSettings{Actor: role.Name}
	var err error
	if s.Candidates, err = c.sentCandidates(role, b, builder); err != nil {
		return s, err
	}
	s.Logins = c.logins(s.Candidates)
	s.ActorDef, s.Agents = c.sentActor(role)
	s.ActorDef.Tier = string(resolve.ResolveTier("", s.Candidates[0], c.registry, role.Name))
	return s, nil
}

// EncodeRoundSettings checks s as the server will and returns it as sent, so what a
// server would refuse never leaves this machine. own are paths of this machine
// that must not be in it.
func EncodeRoundSettings(s remote.RoundSettings, own ...string) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("%w; nothing was sent", err)
	}
	if err := refuseOwnPaths(s, own); err != nil {
		return nil, err
	}
	body, err := roles.Encode(s)
	if err != nil {
		return nil, err
	}
	if len(body) > remote.MaxRoundSettingsBytes {
		return nil, fmt.Errorf("%w: %d bytes, over the %d cap; nothing was sent", remote.ErrBadSettings, len(body), remote.MaxRoundSettingsBytes)
	}
	return body, nil
}

// sentCandidates is the actor's list in order without the entries that are off,
// with the named or pinned one first. A named one may be off.
func (c roundConfig) sentCandidates(role roles.Role, b store.Binding, builder string) ([]candidate.Candidate, error) {
	first := builder
	if first == "" && b.BuilderPinned {
		first = b.BuilderCandidate
	}
	var out []candidate.Candidate
	found := false
	for _, ranked := range role.Ranked {
		cand, err := c.candidates.Resolve(ranked.Token)
		if err != nil {
			continue
		}
		cand = travelling(cand)
		switch {
		case first != "" && cand.Ref().String() == candidate.StripEffort(first):
			out, found = slices.Insert(out, 0, cand), true
		case !ranked.Off:
			out = append(out, cand)
		}
	}
	if builder != "" && !found {
		return nil, fmt.Errorf("%w %s: %w", ErrBadBuilder, builder, resolve.ErrRoleNotServed)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("actor %s has no candidate on this machine: %w", role.Name, resolve.ErrRoleNotServed)
	}
	return out, nil
}

// travelling is c without what only means something on this machine.
func travelling(c candidate.Candidate) candidate.Candidate {
	c.Tree, c.Roles, c.DialogPatterns = "", nil, nil
	return c
}

// logins names this machine's accounts of each pool the candidates use: the
// names alone, for the server to match to its own.
func (c roundConfig) logins(candidates []candidate.Candidate) map[string][]string {
	out := map[string][]string{}
	for _, cand := range candidates {
		pool := remote.LoginPool(cand.Harness, cand.Provider)
		if _, done := out[pool]; done {
			continue
		}
		for _, a := range c.accounts.Pool(account.Kind(cand.Harness), cand.Provider) {
			out[pool] = append(out[pool], a.Name)
		}
	}
	return out
}

// sentActor is the actor's definition and every agent of this machine's config
// it runs or dispatches to. An agent relevo ships is not sent: the server has
// its own copy.
func (c roundConfig) sentActor(role roles.Role) (roles.Actor, map[string]remote.AgentBundle) {
	agents := map[string]remote.AgentBundle{}
	def, ok := c.actors[role.Name]
	if ok {
		def.Placement, def.Candidates, def.Check = nil, nil, nil
		c.addAgent(agents, def.Agent)
	} else {
		def = roles.Actor{Outputs: role.Outputs, Scope: role.Scope, Skills: role.Skills}
		def.Agent = c.legacyAgent(agents, role)
	}
	for _, d := range role.Definitions {
		for _, name := range d.Requires {
			c.addAgent(agents, name)
		}
	}
	return def, agents
}

// legacyAgent names the agent of a role that comes from an older config form,
// which names definitions per harness and no agent. A role whose definitions
// are not all one shipped agent becomes an agent of its own.
func (c roundConfig) legacyAgent(agents map[string]remote.AgentBundle, role roles.Role) string {
	shipped := ""
	same := true
	native := map[string]roles.DefRow{}
	for kind, d := range role.Definitions {
		native[kind] = roles.DefRow{Agent: d.Agent, Requires: d.Requires}
		if d.Custom || (shipped != "" && shipped != d.Agent) {
			same = false
		}
		shipped = d.Agent
	}
	if same && shipped != "" {
		return shipped
	}
	shape := string(agentsrc.ShapeWriter)
	if role.Shape == harness.ShapeConsult {
		shape = string(agentsrc.ShapeReader)
	}
	agents[role.Name] = remote.AgentBundle{Entry: roles.AgentEntry{Shape: shape, Native: native}}
	return role.Name
}

// addAgent adds the config's agent of that name, or the one whose definition has
// it for some harness, and nothing when the config has neither.
func (c roundConfig) addAgent(agents map[string]remote.AgentBundle, name string) {
	for key, doc := range c.agents {
		if _, done := agents[key]; done || (key != name && !defines(doc, name)) {
			continue
		}
		b := remote.AgentBundle{Entry: doc.Entry}
		for kind, f := range doc.Files {
			if b.Files == nil {
				b.Files = map[string][]byte{}
			}
			b.Files[kind] = f.Contents
		}
		agents[key] = b
	}
}

func defines(doc config.AgentEntryDoc, name string) bool {
	for _, d := range doc.Entry.Native {
		if d.Agent == name {
			return true
		}
	}
	return false
}

// refuseOwnPaths refuses settings that name this machine's home directory, one of
// own or its repository anywhere: an agent's text or a check written for this
// machine would fail there, and would tell the server where its sender works.
func refuseOwnPaths(s remote.RoundSettings, own []string) error {
	var texts []string
	for _, a := range s.Agents {
		texts = append(texts, a.Entry.Source)
		for _, body := range a.Files {
			texts = append(texts, string(body))
		}
	}
	s.Agents = nil
	rest, err := plainTexts(s)
	if err != nil {
		return err
	}
	if namesOwnDir(append(texts, rest...), own) {
		return errors.New("the round's settings name a directory of this machine, which is never sent to a server: look in the check, the actor and the agent's text; nothing was sent")
	}
	return nil
}

// namesOwnDir reports whether one of texts names this machine's home directory,
// one of own or the repository one of own is in.
func namesOwnDir(texts, own []string) bool {
	own = withRepoRoots(own)
	if home, err := os.UserHomeDir(); err == nil {
		own = append(own, home)
	}
	return slices.ContainsFunc(own, func(dir string) bool {
		return strings.Trim(dir, "/.") != "" && slices.ContainsFunc(texts, func(t string) bool { return namesDir(t, dir) })
	})
}

// withRepoRoots is own with the root of the repository each directory is in: a
// round may be started below it, and only that start directory is on record. A
// start through a link into the repository finds the root behind the link.
func withRepoRoots(own []string) []string {
	out := slices.Clone(own)
	for _, dir := range own {
		if !filepath.IsAbs(dir) {
			continue
		}
		out = append(out, repoRoot(dir))
		if target, err := filepath.EvalSymlinks(dir); err == nil && target != dir {
			out = append(out, target, repoRoot(target))
		}
	}
	return out
}

// repoRoot is the nearest directory from dir up that holds a .git, a directory or
// the file of a worktree, and dir when none does.
func repoRoot(dir string) string {
	for at := dir; ; at = filepath.Dir(at) {
		if _, err := os.Lstat(filepath.Join(at, ".git")); err == nil {
			return at
		}
		if filepath.Dir(at) == at {
			return dir
		}
	}
}

// plainTexts is every string of v as it was written: the encoding escapes
// characters a path may hold. Reading them back from it misses no field.
func plainTexts(v any) ([]string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var tree any
	if err := json.Unmarshal(body, &tree); err != nil {
		return nil, err
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for key, item := range v {
				out = append(out, key)
				walk(item)
			}
		}
	}
	walk(tree)
	return out, nil
}

// namesDir reports whether text names dir or something below it. A directory may
// be as short as /app, which cmd/app and /application also hold.
func namesDir(text, dir string) bool {
	for at := 0; ; {
		i := strings.Index(text[at:], dir)
		if i < 0 {
			return false
		}
		start, end := at+i, at+i+len(dir)
		if startsPath(text[:start]) && endsName(text[end:]) {
			return true
		}
		at = start + 1
	}
}

// startsPath reports whether a path right after before is absolute, not the rest
// of a relative one. file:///app and the attached -C/app are absolute.
func startsPath(before string) bool {
	word := before[strings.LastIndexFunc(before, func(r rune) bool { return !pathRune(r) })+1:]
	return strings.Trim(word, "/") == "" || (word[0] == '-' && !strings.Contains(word, "/"))
}

// endsName reports whether a name right before after is complete there. A dot
// that ends a sentence is no part of it.
func endsName(after string) bool {
	after = strings.TrimLeft(after, ".")
	r, _ := utf8.DecodeRuneInString(after)
	return after == "" || !pathRune(r) || r == '/'
}

func pathRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-.~/", r)
}
