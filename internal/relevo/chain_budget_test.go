package relevo

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
)

// A budget over a server's bounds is refused before the server is asked, naming the
// place here that holds it: upgrading the server would change nothing.
func TestServerChainRefusesABudgetOverTheBoundsHere(t *testing.T) {
	t.Parallel()
	overPolicy := policy.Policy{Gate: &policy.GatePolicy{Regate: ptr(11)}, Chain: &policy.ChainPolicy{MaxCorrections: ptr(21)}}
	for name, tc := range map[string]struct {
		pol  policy.Policy
		opts ChainOptions
		want string
	}{
		"policy corrections":                  {policy.Policy{Chain: &policy.ChainPolicy{MaxCorrections: ptr(21)}}, ChainOptions{}, "policy chain.max_corrections is 21, and a server takes 0 to 20 for a chain; nothing was sent"},
		"policy regate":                       {policy.Policy{Gate: &policy.GatePolicy{Regate: ptr(11)}}, ChainOptions{}, "policy gate.regate is 11, and a server takes 0 to 10 for a chain; nothing was sent"},
		"flag corrections":                    {policy.Policy{}, ChainOptions{MaxCorrections: ptr(30)}, "--max-corrections is 30, and a server takes 0 to 20 for a chain; nothing was sent"},
		"flag regate":                         {policy.Policy{}, ChainOptions{Regate: ptr(30)}, "--regate is 30, and a server takes 0 to 10 for a chain; nothing was sent"},
		"param over a flag":                   {policy.Policy{}, ChainOptions{Regate: ptr(1), Params: map[string]string{"regate": "-1"}}, "--param regate is -1, and a server takes 0 to 10 for a chain; nothing was sent"},
		"flags at the bounds over the policy": {overPolicy, ChainOptions{MaxCorrections: ptr(remote.MaxChainCorrections), Regate: ptr(remote.MaxChainRegate)}, ""},
	} {
		fr := chainServerFake()
		rt, fg, _ := chainServerRuntime(t, fr)
		rt.Policy = tc.pol
		opts := chainServerOpts(t)
		opts.MaxCorrections, opts.Regate, opts.Params = tc.opts.MaxCorrections, tc.opts.Regate, tc.opts.Params
		_, err := ChainStart(context.Background(), rt, opts)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v, want it sent", name, err)
			}
			continue
		}
		if err == nil || err.Error() != tc.want || !errors.Is(err, refusal.ErrRefused) {
			t.Errorf("%s: err = %v, want the refusal %q", name, err, tc.want)
		}
		if len(fr.calls) != 0 {
			t.Errorf("%s: calls = %v, want the server not asked", name, fr.calls)
		}
		assertNothingCreated(t, rt, fg, "shop")
	}
}

// A resume sends the budgets it was given alone, and they are held to the same
// bounds. A policy over them says nothing about a chain that has its own.
func TestServerChainResumeRefusesABudgetOverTheBoundsHere(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		opts ResumeOptions
		want string
	}{
		"flag corrections": {ResumeOptions{MaxCorrections: ptr(21)}, "--max-corrections is 21, and a server takes 0 to 20 for a chain; nothing was sent"},
		"param regate":     {ResumeOptions{Params: map[string]string{"regate": "11"}}, "--param regate is 11, and a server takes 0 to 10 for a chain; nothing was sent"},
		"the policy alone": {ResumeOptions{}, ""},
	} {
		fr := chainServerFake()
		rt, _, _ := chainServerRuntime(t, fr)
		rt.Policy = policy.Policy{Chain: &policy.ChainPolicy{MaxCorrections: ptr(21)}}
		seedServerChain(t, rt, "shop")
		tc.opts.Name = "shop"
		_, err := ChainResume(context.Background(), rt, tc.opts)
		if tc.want == "" {
			if !strings.Contains(strings.Join(fr.calls, " "), "ChainResume") {
				t.Errorf("%s: calls = %v (%v), want the resume sent", name, fr.calls, err)
			}
			continue
		}
		if err == nil || err.Error() != tc.want || !errors.Is(err, refusal.ErrRefused) || len(fr.calls) != 0 {
			t.Errorf("%s: err = %v after %v, want the refusal %q before the server is asked", name, err, fr.calls, tc.want)
		}
	}
}

// The bounds are a server's: a chain on this machine takes what its owner set.
func TestLocalChainTakesABudgetOverAServersBounds(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{MaxCorrections: ptr(21), Regate: ptr(11)})
}

// Each answer of a server reaches the person with one hint about what to upgrade.
func TestServerChainSaysOnceWhatToUpgrade(t *testing.T) {
	t.Parallel()
	for message, want := range map[string]string{
		`workflow "default" is not the one this server has; upgrade the older relevo, the server's or the one that sends the chain`: "",
		"step x: rule 2": "; a server older than this client may not know its workflow, so upgrade the server if it is older",
	} {
		fr := chainServerFake()
		fr.createChainErr = &client.HTTPError{Status: http.StatusBadRequest, Body: remote.ErrorBody{Code: remote.CodeInvalid, Message: message}}
		rt, _, _ := chainServerRuntime(t, fr)
		_, err := ChainStart(context.Background(), rt, chainServerOpts(t))
		if want := "the server refused this chain: " + message + want; err == nil || err.Error() != want || !errors.Is(err, refusal.ErrRefused) {
			t.Errorf("err = %v, want the refusal %q", err, want)
		}
	}
}
