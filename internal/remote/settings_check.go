package remote

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/roles"
)

var (
	providerRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	modelRe    = regexp.MustCompile(`^[A-Za-z0-9@][^\s\x00-\x1f\x7f]{0,199}$`)
	loginRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,23}$`)
	// secretRe finds the shapes of keys and tokens nobody types by accident. It
	// must cover at least what a bug report redacts.
	secretRe = regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}|(ghp_|gho_|ghs_|ghu_|github_pat_)[A-Za-z0-9_]{16,}|glpat-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|-----BEGIN [A-Z ]*PRIVATE KEY`)
	// secretFlagRe finds an argument whose value is a secret by its name. "tokens"
	// is how a limit on the text's length is spelled.
	secretFlagRe = regexp.MustCompile(`(?i)(token|(api[-_]?key|secret|password|credential)s?)$`)
)

// Validate refuses settings that break a rule both sides hold to. The sender
// runs it to fail before anything leaves the machine, the server before
// anything is stored. No message repeats a value that could be a secret.
func (s RoundSettings) Validate() error {
	if err := s.checkActor(); err != nil {
		return err
	}
	if err := s.checkCandidates(); err != nil {
		return err
	}
	if err := s.checkLogins(); err != nil {
		return err
	}
	if err := s.checkAgents(); err != nil {
		return err
	}
	if err := s.checkNumbers(); err != nil {
		return err
	}
	if err := s.checkNoSecret(); err != nil {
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
	role, _ := reg.Role(s.Actor)
	if role.Shape == harness.ShapeConsult && (s.Check != "" || s.Repairs > 0) {
		return badSettings("a reader round has no check")
	}
	return nil
}

func (s RoundSettings) checkActor() error {
	if s.Actor == "" {
		return badSettings("actor is required")
	}
	if len(s.ActorDef.Placement) > 0 {
		return badSettings("actor %s: placement is the sending machine's own", s.Actor)
	}
	if len(s.ActorDef.Candidates) > 0 {
		return badSettings("actor %s: its candidates belong in candidates", s.Actor)
	}
	lists := len(s.ActorDef.Outputs) > maxListItems || len(s.ActorDef.Skills) > maxListItems
	if sc := s.ActorDef.Scope; lists || (sc != nil && tooLong(sc.Paths)) {
		return badSettings("actor %s: too many or too long outputs, skills or scope paths", s.Actor)
	}
	return nil
}

func (s RoundSettings) checkCandidates() error {
	if len(s.Candidates) == 0 {
		return badSettings("there are no candidates")
	}
	if len(s.Candidates) > maxCandidates {
		return badSettings("%d candidates, over the cap of %d", len(s.Candidates), maxCandidates)
	}
	for i, c := range s.Candidates {
		if why := candidateRefusal(c); why != "" {
			return badSettings("candidate %d (%s): %s", i+1, candidateLabel(c), why)
		}
	}
	return nil
}

// candidateLabel names a candidate in a refusal only by what is known to be a
// plain name.
func candidateLabel(c candidate.Candidate) string {
	if candidate.IsName(c.Name) {
		return c.Name
	}
	return "unnamed"
}

func candidateRefusal(c candidate.Candidate) string {
	h, ok := harness.Lookup(c.Harness)
	switch {
	case !candidate.IsName(c.Name):
		return "it has no valid name"
	case !ok:
		return "unknown harness"
	case !providerRe.MatchString(c.Provider) || !modelRe.MatchString(c.Model):
		return "its provider or model is not a plain name"
	case c.Tree != "" || len(c.Roles) > 0 || len(c.DialogPatterns) > 0:
		return "tree, roles and dialog_patterns are the sending machine's own"
	case tooLong(c.ExtraArgs) || tooLong(c.LimitPatterns) || tooLong(c.DenialPatterns):
		return "its extra_args or patterns are too many or too long"
	case c.Windows != nil && len(c.Windows.Only)+len(c.Windows.Avoid) > maxListItems:
		return "it has too many windows"
	}
	// First what is private, so a refusal never goes on to name it.
	if why := privateArg(c.ExtraArgs); why != "" {
		return why
	}
	return h.SentArgsRefusal(c.ExtraArgs)
}

// tooLong reports a list over the caps, or an item a process could not take.
func tooLong(items []string) bool {
	return len(items) > maxListItems || slices.ContainsFunc(items, func(s string) bool {
		return len(s) > maxItemBytes || strings.ContainsRune(s, 0)
	})
}

// privateArg says why an argument list holds something that belongs to the
// sending machine: a path on its disk, or a secret.
func privateArg(args []string) string {
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		if secretRe.MatchString(a) || (strings.HasPrefix(name, "-") && secretFlagRe.MatchString(name)) {
			return "extra_args holds a key or token, which is never sent to a server"
		}
		for _, part := range strings.FieldsFunc(a, func(r rune) bool { return strings.ContainsRune("=,:;@'\"[]{} ", r) }) {
			if strings.HasPrefix(part, "//") && !strings.HasPrefix(part, "///") {
				continue
			}
			if strings.HasPrefix(part, "/") || strings.HasPrefix(part, "~") || strings.HasPrefix(part, "$") || strings.HasPrefix(part, `\`) {
				return "extra_args holds a path on the sending machine"
			}
		}
	}
	return ""
}

func (s RoundSettings) checkLogins() error {
	pools := map[string]bool{}
	for _, c := range s.Candidates {
		pools[LoginPool(c.Harness, c.Provider)] = true
	}
	for pool, names := range s.Logins {
		if !pools[pool] {
			return badSettings("logins names a pool no candidate uses")
		}
		if len(names) == 0 || len(names) > maxListItems {
			return badSettings("logins of %s: want 1 to %d names", pool, maxListItems)
		}
		for _, n := range names {
			if !loginRe.MatchString(n) {
				return badSettings("logins of %s: not an account name", pool)
			}
		}
	}
	return nil
}

func (s RoundSettings) checkAgents() error {
	if len(s.Agents) > maxAgents {
		return badSettings("%d agents, over the cap of %d", len(s.Agents), maxAgents)
	}
	total := 0
	for _, name := range slices.Sorted(maps.Keys(s.Agents)) {
		a := s.Agents[name]
		if len(a.Entry.Source) > MaxAgentFileBytes {
			return badSettings("agent %.64q: its source is over %d bytes", name, MaxAgentFileBytes)
		}
		total += len(a.Entry.Source)
		for _, kind := range slices.Sorted(maps.Keys(a.Files)) {
			body := a.Files[kind]
			total += len(body)
			if why := agentFileRefusal(a.Entry, kind, body); why != "" {
				return badSettings("agent %.64q: %s", name, why)
			}
		}
		if secretRe.MatchString(a.Entry.Source) {
			return badSettings("agent %.64q: its source holds a key or token, which is never sent to a server", name)
		}
	}
	if total > MaxAgentsBytes {
		return badSettings("the agents are %d bytes, over the %d cap", total, MaxAgentsBytes)
	}
	return nil
}

func agentFileRefusal(entry roles.AgentEntry, kind string, body []byte) string {
	_, named := entry.Native[kind]
	switch {
	case !named:
		return "it has a file for a harness its entry does not name"
	case len(body) > MaxAgentFileBytes:
		return "its " + kind + " file is too large"
	case !utf8.Valid(body) || slices.Contains(body, 0):
		return "its " + kind + " file is not text"
	case secretRe.Match(body):
		return "its " + kind + " file holds a key or token, which is never sent to a server"
	}
	return ""
}

// checkNoSecret reads every remaining text at once, so a field with no check of
// its own cannot carry a key. The agents were read one by one before, because
// their files are encoded here.
func (s RoundSettings) checkNoSecret() error {
	s.Agents = nil
	body, err := json.Marshal(s)
	if err != nil {
		return badSettings("%v", err)
	}
	if secretRe.Match(body) {
		return badSettings("a key or token is in the actor or a candidate, and none is ever sent to a server")
	}
	return nil
}

func (s RoundSettings) checkNumbers() error {
	switch {
	case len(s.Check) > maxCheckBytes || strings.ContainsRune(s.Check, 0):
		return badSettings("the check is too long")
	case secretRe.MatchString(s.Check):
		return badSettings("the check holds a key or token, which is never sent to a server")
	case s.TimeoutMS < 0 || s.TimeoutMS > maxTimeoutMS:
		return badSettings("timeout_ms %d: want 0 to %d", s.TimeoutMS, maxTimeoutMS)
	case s.Repairs < 0 || s.Repairs > maxRepairs:
		return badSettings("repairs %d: want 0 to %d", s.Repairs, maxRepairs)
	}
	return nil
}
