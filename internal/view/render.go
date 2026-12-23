package view

import (
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/chatlabel"
	"github.com/fuad-daoud/relevo/internal/reporttail"
	"github.com/fuad-daoud/relevo/internal/sanitize"
	"github.com/fuad-daoud/relevo/internal/usage"
)

func mastermindNameOrID(b BindingStatus) string {
	if b.MasterMindName != "" {
		return b.MasterMindName
	}
	return b.MasterMindID
}

// RenderStatus formats a Report for a terminal.
func RenderStatus(r Report) string {
	var sb strings.Builder
	sb.WriteString(OldCopyLine(r.OldCopy))
	sb.WriteString(renderStatus(r))
	writeMachines(&sb, r)
	return sb.String()
}

func renderStatus(r Report) string {
	var sb strings.Builder

	switch {
	case len(r.Bindings) == 0 && r.DoneHidden > 0:
		// The footer says "clear" and not "free": gc frees disk only for
		// relevo-created worktrees, and the footer must not overpromise.
		fmt.Fprintf(&sb, "%d done · relevo unbind --done to clear\n", r.DoneHidden)
		writeMachineBlocks(&sb, r, false)
		return sb.String()

	case len(r.Bindings) == 0:
		sb.WriteString("no bindings\n")
		writeMachineBlocks(&sb, r, false)
		return sb.String()
	}

	for _, b := range r.Bindings {
		if b.Chain != nil {
			writeChainRow(&sb, b)
			continue
		}
		writeBindingRow(&sb, b)
	}

	writeMachineBlocks(&sb, r, r.DoneHidden > 0)

	if r.DoneHidden > 0 {
		fmt.Fprintf(&sb, "%d done · relevo unbind --done to clear\n", r.DoneHidden)
	}

	return sb.String()
}

// writeMachineBlocks renders what is about the machine and not about one binding.
func writeMachineBlocks(sb *strings.Builder, r Report, trailingBlank bool) {
	if len(r.Gated) > 0 {
		writeGatedBlock(sb, r.Gated, trailingBlank || len(r.Uncollected)+len(r.SettingConflicts) > 0)
	}
	if len(r.SettingConflicts) > 0 {
		sb.WriteString(RenderSettingConflicts(r.SettingConflicts))
		if trailingBlank || len(r.Uncollected) > 0 {
			sb.WriteString("\n")
		}
	}
	if len(r.Uncollected) == 0 {
		return
	}
	sb.WriteString("not collected\n")
	for _, p := range r.Uncollected {
		what := p.Server
		if p.Round > 0 {
			what = fmt.Sprintf("%s  %s round %d", p.Server, p.Binding, p.Round)
		}
		fmt.Fprintf(sb, "  %s  since %s  %s\n",
			sanitize.StripControls(what), p.Since.Local().Format("2006-01-02 15:04"), sanitize.StripControls(p.Reason))
	}
	if trailingBlank {
		sb.WriteString("\n")
	}
}

func writeBindingRow(sb *strings.Builder, b BindingStatus) {
	writeRoundLine(sb, b)
	writeMasterMindLine(sb, b)
	writeBuilderLine(sb, b)
	writeRowTrailer(sb, b)
}

// writeChainRow renders one chain's block in place of its members' rows. A
// member's own block still renders through writeBindingRow, underneath, in
// the status <chain> view.
func writeChainRow(sb *strings.Builder, b BindingStatus) {
	cwd := b.CWD
	if cwd == "" {
		cwd = "-"
	}
	fmt.Fprintf(sb, "%-8s %-40s chain  %s  %s", b.Name, cwd, b.Chain.Status, ChainSegment(*b.Chain))
	if pending := ChainPendingSegment(*b.Chain); pending != "" {
		fmt.Fprintf(sb, "  %s", sanitize.StripControls(pending))
	}
	if b.Detail != "" {
		fmt.Fprintf(sb, "\n  reason   %s", reasonLines(b.Detail))
	}
	fmt.Fprint(sb, "\n")
}

// reasonLines is a chain's reason for the reason line. A reason holds several
// lines, its sentences and a check's log tail, so each is sanitized alone and
// continues under the first; stripping the whole text would delete the line
// breaks and run them together.
func reasonLines(reason string) string {
	lines := strings.Split(strings.TrimRight(reason, "\n"), "\n")
	for i, line := range lines {
		lines[i] = sanitize.StripControls(line)
	}
	return strings.Join(lines, "\n           ")
}

func writeRoundLine(sb *strings.Builder, b BindingStatus) {
	fmt.Fprintf(sb, "%-8s %-40s round %-3d %s", b.Name, b.CWD, b.Round, b.Display)
	// The land state sits on the round line, where the human reads what
	// happened to the branch.
	if b.Landed != "" {
		fmt.Fprintf(sb, "  %s", b.Landed)
	}
	// The stale age sits right after the state word, where a human scanning
	// for what has been waiting the longest looks.
	if b.Stale != "" {
		fmt.Fprintf(sb, "  %s", b.Stale)
	}
	if b.Dirty {
		fmt.Fprint(sb, " dirty")
	}
	// Zero stays out of the row entirely: +0c on every healthy binding
	// would be noise, not information.
	if b.Consults > 0 {
		fmt.Fprintf(sb, " +%dc", b.Consults)
	}
	// The newest reviewer verdict, while it judged the round just closed:
	// "verdict: rejected (2 reasons)".
	if b.Verdict != "" {
		fmt.Fprintf(sb, " %s", b.Verdict)
	}
	if b.Live != nil {
		fmt.Fprintf(sb, "  +%d/-%d in %d", b.Live.Added, b.Live.Removed, b.Live.Files)
		if b.Live.Shared {
			fmt.Fprint(sb, " (shared tree)")
		}
	}
	if b.QuietFor != "" {
		fmt.Fprintf(sb, "  quiet %s", b.QuietFor)
	}
	if b.Unread {
		fmt.Fprint(sb, "  ●new")
	}
	fmt.Fprint(sb, "\n")
}

// writeMasterMindLine renders the mastermind line. An empty label leaves the
// line byte-identical to the line that existed before these fields.
func writeMasterMindLine(sb *strings.Builder, b BindingStatus) {
	fmt.Fprintf(sb, "  MasterMind  %-14s %-8s route %s",
		mastermindNameOrID(b), b.MasterMindKind, b.MasterMindRoute)
	if b.MasterMindRoute == "push" && !b.MasterMindRouteLive {
		fmt.Fprint(sb, " (MasterMind gone: run relevo mastermind init)")
	}
	if b.MasterMindChatLabel != "" || b.MasterMindChatLink != "" {
		lbl := chatlabel.Label{Text: b.MasterMindChatLabel, Link: b.MasterMindChatLink}
		fmt.Fprintf(sb, " · %s", lbl.String())
	}
	fmt.Fprint(sb, "\n")
}

// writeBuilderLine renders the runner line.
func writeBuilderLine(sb *strings.Builder, b BindingStatus) {
	builderLabel := b.BuilderName
	if builderLabel == "" {
		builderLabel = b.BuilderCandidate
	}
	if b.Headless != nil {
		fmt.Fprintf(sb, "  runner  %-14s %-8s %-9s", b.ProcessWord(), b.BuilderKind, b.BuilderStatus)
		if b.Headless.PID != 0 {
			fmt.Fprintf(sb, " pid %d since %s ", b.Headless.PID, b.Headless.StartedAt.Local().Format("15:04"))
		} else {
			fmt.Fprint(sb, " ")
		}
		fmt.Fprintf(sb, "`%s`", builderLabel)
	} else {
		fmt.Fprintf(sb, "  runner  %-14s %-8s %-9s `%s`",
			"remote", b.BuilderKind, b.BuilderStatus, builderLabel)
	}
	// The account a pool drawn round used sits beside the builder name, where a
	// human looks for which login was burned. Empty on a host with no accounts.
	if b.BuilderAccount != "" {
		fmt.Fprintf(sb, "   account %s", b.BuilderAccount)
	}
	// A builder row is the common case: the actor is always set, so
	// printing it would end every row in "actor builder". Only a row whose
	// runner plays some other actor names it here.
	if b.Role != "builder" {
		fmt.Fprintf(sb, "   actor %s", b.Role)
	}
	if b.Switches > 0 {
		fmt.Fprintf(sb, "   switched %dx", b.Switches)
	}
	fmt.Fprint(sb, "\n")
}

// writeRowTrailer renders the lines below the runner line.
func writeRowTrailer(sb *strings.Builder, b BindingStatus) {
	if b.Headless != nil {
		for _, line := range b.Headless.Tail {
			fmt.Fprintf(sb, "  log      %s\n", line)
		}
	}
	if b.Detail != "" {
		fmt.Fprintf(sb, "  detail   %s\n", b.Detail)
	}
	if b.Last != nil {
		fmt.Fprintf(sb, "  last     %s %s %s round %d",
			b.Last.TS.Local().Format("15:04:05"), b.Last.Kind, b.Last.Direction, b.Last.Round)
		if b.Last.Note != "" {
			fmt.Fprintf(sb, " (%s)", b.Last.Note)
		}
		if b.Last.Outcome != "" && b.Last.Outcome != reporttail.OutcomeDone {
			fmt.Fprintf(sb, " %s", b.Last.Outcome)
		}
		fmt.Fprint(sb, "\n")
	}
	if b.LiveUsage != nil {
		fmt.Fprintf(sb, "  usage    %s\n", strings.Join(usage.LiveParts(*b.LiveUsage), "  "))
	} else if b.LastUsage != nil {
		fmt.Fprintf(sb, "  usage    %s\n", usage.Line(*b.LastUsage))
	}
	if b.Spend != nil {
		fmt.Fprintf(sb, "  spend    %s\n", usage.SpendLine(*b.Spend))
	}
	if b.Pending != nil {
		fmt.Fprintf(sb, "  pending  %s round %d -> mastermind\n\n", b.Pending.Kind, b.Pending.Round)
	} else {
		fmt.Fprint(sb, "  pending  --\n\n")
	}
}

// writeGatedBlock renders the "candidates" block RenderStatus, `relevo
// candidates` and `relevo doctor` all draw from the same ledger.Gate slice
// for: one row per live gate, sharing GateKindText/GateUntilText so the
// wording never drifts between renderers. trailingBlank adds one blank
// line after the block, only when a footer follows it in the output.
func writeGatedBlock(sb *strings.Builder, gates []availability.Gate, trailingBlank bool) {
	sb.WriteString("candidates\n")

	width := 0
	for _, g := range gates {
		if len(gateLabel(g)) > width {
			width = len(gateLabel(g))
		}
	}

	for _, g := range gates {
		fmt.Fprintf(sb, "  %-*s  %-12s  %s  %s",
			width, gateLabel(g), availability.GateKindText(g.Kind), availability.GateTimeText(g.Since), g.UntilText())
		if g.Note != "" {
			fmt.Fprintf(sb, "  %s", g.Note)
		}
		if g.Binding != "" {
			fmt.Fprintf(sb, "  (%s)", g.Binding)
		}
		sb.WriteString("\n")
	}

	if trailingBlank {
		sb.WriteString("\n")
	}
}

// gateLabel is what a gate row prints: the candidate's short name when it has
// one, its token otherwise.
func gateLabel(g availability.Gate) string {
	if g.Name != "" {
		return g.Name
	}
	return g.Token
}
