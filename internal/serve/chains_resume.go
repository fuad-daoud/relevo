package serve

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// writeChainResumeError maps a resume failure; the status was checked before the
// call, so these arms are the backstop for a chain that changed under the lock.
func writeChainResumeError(w http.ResponseWriter, err error) {
	msg := err.Error()
	var open *relevo.RoundOpenError
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
	case errors.As(err, &open):
		// The target member's round is open and alive: the client rebuilds the
		// typed refusal so the CLI prints the conflict and its `relevo stop
		// <member>` next line, exactly as a local refusal does.
		writeErr(w, http.StatusConflict, remote.CodeRoundOpen, msg)
	case errors.Is(err, relevo.ErrChainStillHalted):
		// A resume the halt kept: the reason is the answer, so it is a 409
		// the client rebuilds as a refusal, never the default 500. Typed
		// before the text arms below, so a reason naming another state cannot
		// misroute it.
		writeErr(w, http.StatusConflict, remote.CodeChainStillHalted, msg)
	case errors.Is(err, resolve.ErrTierAboveMax), errors.Is(err, remote.ErrBadSettings),
		errors.Is(err, resolve.ErrAllGated), errors.Is(err, resolve.ErrRoleNotServed),
		errors.Is(err, resolve.ErrCandidateCannotRun), errors.Is(err, harness.ErrTierUnsupported):
		// What was sent cannot run here, as a create answers it. Before the text
		// arms, because the reason may hold any words.
		writeChainPreflightError(w, err)
	case strings.Contains(msg, "is running"):
		writeErr(w, http.StatusConflict, remote.CodeChainRunning, msg)
	case strings.Contains(msg, "is done"):
		writeErr(w, http.StatusConflict, remote.CodeChainDone, msg)
	case errors.Is(err, resolve.ErrUnknownRole):
		// A --param naming an actor the sent settings lack is the caller's to
		// fix, not a crash.
		writeErr(w, http.StatusBadRequest, remote.CodeUnknownActor, msg)
	case errors.Is(err, refusal.ErrRefused):
		// A refusal the resume itself raised, such as a dirty halt, is the
		// caller's next command, not a crash: it rides the still-halted code
		// the client already rebuilds as a refusal.
		writeErr(w, http.StatusConflict, remote.CodeChainStillHalted, msg)
	default:
		writeErr(w, http.StatusInternalServerError, "", msg)
	}
}

// readChainResume reads and checks a resume's body and answers the refusal
// itself. Nothing is written before it passes, so a refused resume leaves the
// chain with the settings it has.
func readChainResume(w http.ResponseWriter, r *http.Request, name string, limits ServerLimits) (relevo.ResumeOptions, string, bool) {
	refused := func() (relevo.ResumeOptions, string, bool) { return relevo.ResumeOptions{}, "", false }
	var req remote.ChainResumeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChainResumeBytes)).Decode(&req); err != nil {
		writeChainBodyError(w, err)
		return refused()
	}
	if req.Settings == nil {
		writeErr(w, http.StatusUpgradeRequired, remote.CodeVersion, upgradeChainSender)
		return refused()
	}
	if bad := cmp.Or(badChainParams(func(name string) string { return req.Params[name] }), validateChainActorIDs(req.ClientActorIDs)); bad != "" {
		writeErr(w, http.StatusBadRequest, remote.CodeInvalid, bad)
		return refused()
	}
	notice, err := checkChainSettings(req.Settings, limits)
	if err != nil {
		writeChainPreflightError(w, err)
		return refused()
	}
	return relevo.ResumeOptions{
		Name: name, Rounds: req.Settings, Named: req.Named, From: req.From, Params: req.Params,
		ClientInstallation: req.ClientInstallation, ClientActorIDs: req.ClientActorIDs,
	}, notice, true
}

// badChainWorkflow holds the budgets a create's workflow carries to the bounds a
// resume is held to. One that does not parse is the preflight's to refuse.
func badChainWorkflow(raw []byte) string {
	def, err := workflow.Parse(raw)
	if err != nil {
		return ""
	}
	return badChainParams(func(name string) string { return workflow.RenderParams(def, "{{params."+name+"}}") })
}

// badChainParams holds the budgets of a create or a resume to this server's
// bounds.
func badChainParams(param func(name string) string) string {
	if name, highest := remote.ChainBudgetOver(param); name != "" {
		return fmt.Sprintf("%s must be 0 to %d", name, highest)
	}
	return ""
}
