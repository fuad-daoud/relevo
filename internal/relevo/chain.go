package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainSettingsOf reads a chain row's stored settings; a row with none reads
// the zero settings, as a chain started under the defaults.
func chainSettingsOf(c db.ChainRow) (chain.Settings, error) {
	var set chain.Settings
	if len(c.SettingsJSON) > 0 {
		if err := json.Unmarshal(c.SettingsJSON, &set); err != nil {
			return chain.Settings{}, fmt.Errorf("chain %s settings: %w", c.Name, err)
		}
	}
	return set, nil
}

func chainPlanPaths(c db.ChainRow) ([]string, error) {
	if len(c.PlanPathsJSON) == 0 {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal(c.PlanPathsJSON, &paths); err != nil {
		return nil, fmt.Errorf("chain %s plan paths: %w", c.Name, err)
	}
	return paths, nil
}

// chainApply advances the chain a closing member belongs to, in the same
// critical section as the close: it loads the chain with the caller's tx,
// builds the awaited workflow event, and performs the action. A close that is
// not the awaited one, or that arrives once the chain stopped, changes
// nothing and writes no trace row.
//
// It returns the closing binding as the caller should save it, which is what the
// store holds by then: where the next step is the same member's, its next round has
// been saved already, and the binding from before would take its process off record.
//
// The close saved wf on the binding, which this clears: once the close is on the
// chain's row, that is where a later relevo finds it. A failure leaves it there.
func chainApply(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, wf *chainCloseWF) (store.Binding, error) {
	owed := b
	b.OwedChain = nil
	c, err := tx.ChainByMember(b.Name)
	if errors.Is(err, store.ErrNotFound) {
		return b, nil
	}
	if err != nil {
		return owed, err
	}
	// A chain that runs on a server is advanced by that server's daemon, not by
	// a close here: this machine mirrors it, and the chain pull moves the
	// mirror.
	if chain.OnServer(c) {
		return b, nil
	}
	if wf == nil {
		return b, nil
	}
	fev, ferr := chainEventFromCloseWF(ctx, rt, tx, c, b, *wf)
	if ferr != nil {
		return owed, ferr
	}
	// The round does not close a second time once the binding has left it, so the close
	// is on the chain's row before the binding forgets it. The seed reads the closing
	// member's closed tree, so persist the advanced round before the chain moves.
	if c, err = chainKeepClose(tx, c, fev); err != nil {
		return owed, err
	}
	if err := tx.Save(b); err != nil {
		return owed, err
	}
	if err := chainAdvance(ctx, rt, tx, c, fev); err != nil {
		return b, err
	}
	return tx.Load(b.Name)
}

// chainSeedView builds one send's inputs: the plan copies the chain holds and
// the members' artifacts for the round that just closed. Every path it names
// is made seed-openable by chainSeedInput, so a seed never names a round_file
// key a runner cannot open. The reviewer, correction and fix-direct seeds name
// the judged builder round -- the closing round itself when the builder closed
// it, the builder's newest closed round when the reviewer did -- and carry
// that round's gate, the plan's cumulative diff, and the round's own prompt
// when it differs from the plan copy. The correction, fix-direct and fixes
// seeds name a reader's own output file rather than the flat NNN-report.md no
// reader writes. The security and fixes seeds name the whole branch diff and
// render no gate.
func chainSeedView(rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, s chain.State, act chain.Action, closedRound int) (workflow.SeedView, error) {
	v := workflow.SeedView{
		Plan: s.Plan, Plans: s.Plans, Corrections: s.Corrections,
		Branch: c.Branch, Base: c.Base,
	}
	chainSeedPlanView(rt, c, s.Plan, &v)

	// The correction and fixes seeds name a reader's own output: the path its
	// report entry carries, never the flat NNN-report.md no reader writes. A
	// failed lookup reads like any other missing input, never a failed close.
	reviewerOutput, securityOutput := "", ""
	switch act.Seed {
	case chain.SeedCorrection, chain.SeedDirectFix:
		reviewer := chainSeedStepBinding(tx, c, def, c.Reviewer, "shipped:review")
		if p, err := chain.MemberReportPath(tx, reviewer, closedRound); err != nil {
			reviewerOutput = chain.SeedMissing(err)
		} else {
			reviewerOutput = chainSeedInput(rt, c, p)
		}
	case chain.SeedFixes:
		security := chainSeedStepBinding(tx, c, def, c.Security, "shipped:scan")
		if p, err := chain.MemberReportPath(tx, security, closedRound); err != nil {
			securityOutput = chain.SeedMissing(err)
		} else {
			securityOutput = chainSeedInput(rt, c, p)
		}
	}

	switch act.Seed {
	case chain.SeedReviewer, chain.SeedCorrection, chain.SeedDirectFix:
		// The judged builder round: the reviewer's own close judged
		// `closedRound`; a correction or fix-direct is seeded from the
		// reviewer's close, so it names the builder's newest closed round.
		builderRound := closedRound
		if act.Seed == chain.SeedCorrection || act.Seed == chain.SeedDirectFix {
			builderRound = chain.NewestClosedRound(tx, c.Builder)
		}
		v.ReportPath = chainSeedInput(rt, c, rt.Store.ReportPath(c.Builder, builderRound))
		v.DiffPath = chainSeedInput(rt, c, rt.Store.DiffPath(c.Builder, builderRound))
		v.BranchDiffPath = v.DiffPath
		rec, err := chain.RoundGate(tx, c.Builder, builderRound)
		if err != nil {
			return workflow.SeedView{}, err
		}
		if rec != nil {
			v.GateResult = chain.GateResult(rec)
			v.GateLogPath = chainSeedInput(rt, c, rec.LogPath)
		}
		v.PlanFiles = chainSeedPlanFiles(rt, tx, c)
		v.PlanDiffPath = chainSeedInput(rt, c, chainPlanDiff(rt, tx, c, c.Builder, builderRound))
		v.RoundPromptPath = chainSeedInput(rt, c, chainRoundPromptPath(rt, v.PlanPath, c.Builder, builderRound))
		v.BuilderRoundKind, v.BuilderRoundOn, v.BuilderRounds, v.DiffFrom =
			chainBuilderPlanView(rt, tx, c, def, s, act, c.Builder, builderRound)
		if act.Seed == chain.SeedCorrection || act.Seed == chain.SeedDirectFix {
			v.OutputPath = reviewerOutput
		}
	case chain.SeedSecurity, chain.SeedFixes:
		if act.Seed == chain.SeedFixes {
			v.OutputPath = securityOutput
		}
		v.BranchDiffPath = chainSeedInput(rt, c,
			chainBranchDiff(rt, tx, c, c.Builder, chain.NewestClosedRound(tx, c.Builder)))
	}
	return v, nil
}

// chainDeliveryMember names the member carrying a chain's end delivery: the
// first surviving member binding in builder, reviewer, planner, security
// order. ok is false when every member is gone, the one case a chain ends
// silently. A read failure that is not "gone" is returned, not treated as
// missing.
func chainDeliveryMember(tx *store.Tx, c db.ChainRow) (name string, b store.Binding, ok bool, err error) {
	for _, member := range view.EndMembers(tx, c) {
		mb, lerr := tx.Load(member)
		if memberGone(lerr) {
			continue
		}
		if lerr != nil {
			return "", store.Binding{}, false, lerr
		}
		return member, mb, true, nil
	}
	return "", store.Binding{}, false, nil
}

// chainTerminalPayload is what the mastermind reads when a chain ends: how
// it ended, where it got to, and the resume command on a halt. The phase, plan
// and correction counts are the row's projected legacy columns, kept in step
// with the state. A halt on a repair arm one check feeds names both resumes
// with their --from steps; any other halt keeps the plain resume. A chain that
// cannot run again names only the close, since its resume is always refused.
func chainTerminalPayload(c db.ChainRow, findings int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "chain %s %s: status %s, phase %s, plan %d/%d, corrections %d, findings %d.",
		c.Name, chainTerminalVerb(chain.Status(c.Status)), c.Status, c.Phase, c.Plan, c.Plans, c.Corrections, findings)
	if c.Reason != "" {
		fmt.Fprintf(&b, " Reason: %s", reasonSentence(c.Reason))
	}
	if c.Status == string(chain.StatusHalted) {
		if chain.CannotResume(c) {
			fmt.Fprintf(&b, " `relevo done %s` closes it.", c.Name)
		} else if check, arm := legacyRepairFrom(c); check != "" {
			fmt.Fprintf(&b, " relevo chain --resume --name %s --from %s re-runs the check, or --from %s sends the repair round again; `relevo done %s` closes it instead.", c.Name, check, arm, c.Name)
		} else {
			fmt.Fprintf(&b, " relevo chain --resume --name %s resumes it once the cause is fixed; `relevo done %s` closes it instead.", c.Name, c.Name)
		}
	}
	fmt.Fprintf(&b, " Branch %s. relevo show %s --trace", c.Branch, c.Name)
	return b.String()
}

// legacyRepairFrom names the --from pair a halted legacy row offers: the
// single feeding check of its stored engine state's standing, and the arm
// itself. A row without a stored workflow, and a standing no single check
// feeds, keep today's text.
func legacyRepairFrom(c db.ChainRow) (string, string) {
	def, err := chain.WorkflowDef(c)
	if err != nil {
		return "", ""
	}
	st, err := chain.WorkflowState(c)
	if err != nil {
		return "", ""
	}
	if check := terminalRepairCheck(def, st.At); check != "" {
		return check, st.At
	}
	return "", ""
}

func chainTerminalVerb(s chain.Status) string {
	switch s {
	case chain.StatusDone:
		return "finished"
	case chain.StatusHalted:
		return "halted"
	case chain.StatusStopped:
		return "stopped"
	}
	return string(s)
}
