package entry

import "testing"

func TestBindingDue(t *testing.T) {
	live := BindingState{Project: "p", ProjectURL: "u", Feature: "f", Ticket: "t", Round: 2}
	with := func(b BindingState, change func(*BindingState)) BindingState { change(&b); return b }
	done := with(live, func(b *BindingState) { b.Done, b.Content = true, "x" })
	for name, c := range map[string]struct {
		before *BindingState
		after  BindingState
		want   bool
	}{
		"created":               {nil, live, true},
		"nothing":               {&live, live, false},
		"next round":            {&live, with(live, func(b *BindingState) { b.Round++ }), false},
		"project":               {&live, with(live, func(b *BindingState) { b.Project = "q" }), true},
		"url":                   {&live, with(live, func(b *BindingState) { b.ProjectURL = "v" }), true},
		"feature":               {&live, with(live, func(b *BindingState) { b.Feature = "g" }), true},
		"ticket":                {&live, with(live, func(b *BindingState) { b.Ticket = "s" }), true},
		"finished":              {&live, done, true},
		"taken up again":        {&done, live, false},
		"finished as before":    {&done, done, false},
		"changed when finished": {&done, with(done, func(b *BindingState) { b.Content = "y" }), true},
		"removed":               {&done, with(done, func(b *BindingState) { b.Removed = true }), true},
		"live content":          {&live, with(live, func(b *BindingState) { b.Content = "y" }), false},
	} {
		if got := BindingDue(c.before, c.after); got != c.want {
			t.Errorf("%s: BindingDue = %t, want %t", name, got, c.want)
		}
	}
}

func TestRoundDue(t *testing.T) {
	on := func(n int) *BindingState { return &BindingState{Round: n} }
	done := &BindingState{Round: 1, Done: true}
	gone := &BindingState{Round: 1, Removed: true}
	row := RoundState{Exists: true}
	sent := RoundState{Exists: true, Prompted: true}
	asks := RoundState{Exists: true, Prompted: true, NeedsOwner: "halted"}
	owes := RoundState{Exists: true, Prompted: true, Owes: true}
	for name, c := range map[string]struct {
		change RoundChange
		phase  Phase
		owes   bool
	}{
		"no row":                      {RoundChange{WasOf: on(1), IsOf: *on(1), Changed: true}, "", false},
		"a runner was chosen":         {RoundChange{After: row, WasOf: on(1), IsOf: *on(1), Changed: true}, "", false},
		"sent":                        {RoundChange{Before: row, After: sent, WasOf: on(1), IsOf: *on(1), Changed: true}, PhaseStarted, false},
		"sent with the binding":       {RoundChange{After: sent, IsOf: *on(1), Changed: true}, PhaseStarted, false},
		"its progress":                {RoundChange{Before: sent, After: sent, WasOf: on(1), IsOf: *on(1), Changed: true}, "", false},
		"waits for the owner":         {RoundChange{Before: sent, After: asks, WasOf: on(1), IsOf: *on(1), Changed: true}, PhaseNeedsOwner, false},
		"still waits":                 {RoundChange{Before: asks, After: asks, WasOf: on(1), IsOf: *on(1), Changed: true}, "", false},
		"waits for another reason":    {RoundChange{Before: RoundState{Exists: true, Prompted: true, NeedsOwner: "x"}, After: asks, WasOf: on(1), IsOf: *on(1)}, PhaseNeedsOwner, false},
		"goes on":                     {RoundChange{Before: asks, After: sent, WasOf: on(1), IsOf: *on(1), Changed: true}, "", false},
		"the next round":              {RoundChange{Before: sent, After: sent, WasOf: on(1), IsOf: *on(2)}, PhaseFinished, false},
		"finished while one is open":  {RoundChange{Before: sent, After: sent, WasOf: on(1), IsOf: *on(2), Unsettled: true}, PhaseFinished, false},
		"the binding is done":         {RoundChange{Before: sent, After: sent, WasOf: on(1), IsOf: *done}, PhaseFinished, false},
		"first saved when closed":     {RoundChange{After: sent, WasOf: on(2), IsOf: *on(2), Changed: true}, PhaseFinished, false},
		"closed and the same":         {RoundChange{Before: sent, After: sent, WasOf: on(2), IsOf: *on(2)}, "", false},
		"a later event":               {RoundChange{Before: sent, After: sent, WasOf: on(2), IsOf: *on(2), Changed: true}, PhaseLater, false},
		"a later event, one open":     {RoundChange{Before: sent, After: sent, WasOf: on(2), IsOf: *on(2), Changed: true, Unsettled: true}, "", true},
		"still open":                  {RoundChange{Before: owes, After: owes, WasOf: on(2), IsOf: *on(2), Unsettled: true}, "", true},
		"the last one settled":        {RoundChange{Before: owes, After: owes, WasOf: on(2), IsOf: *on(2)}, PhaseLater, false},
		"removed while one is open":   {RoundChange{Before: owes, After: owes, WasOf: done, IsOf: *gone, Unsettled: true}, PhaseLater, false},
		"removed and nothing owed":    {RoundChange{Before: sent, After: sent, WasOf: done, IsOf: *gone}, "", false},
		"of a binding taken up again": {RoundChange{Before: sent, After: sent, WasOf: done, IsOf: *on(1)}, "", false},
	} {
		c.change.Number = 1
		phase, owes := RoundDue(c.change)
		if phase != c.phase || owes != c.owes {
			t.Errorf("%s: RoundDue = %q, %t, want %q, %t", name, phase, owes, c.phase, c.owes)
		}
	}
}

func TestChainDue(t *testing.T) {
	running := ChainState{Status: "running", Project: "p", Feature: "f", Ticket: "t"}
	with := func(c ChainState, change func(*ChainState)) ChainState { change(&c); return c }
	halted := with(running, func(c *ChainState) { c.Status, c.Over, c.Content = "halted", true, "x" })
	for name, c := range map[string]struct {
		before *ChainState
		after  ChainState
		want   bool
	}{
		"started":           {nil, running, true},
		"a step":            {&running, with(running, func(c *ChainState) { c.Content = "y" }), false},
		"halted":            {&running, halted, true},
		"resumed":           {&halted, running, true},
		"halted as before":  {&halted, halted, false},
		"changed when over": {&halted, with(halted, func(c *ChainState) { c.Content = "y" }), true},
		"project":           {&running, with(running, func(c *ChainState) { c.Project = "q" }), true},
		"feature":           {&running, with(running, func(c *ChainState) { c.Feature = "q" }), true},
		"ticket":            {&running, with(running, func(c *ChainState) { c.Ticket = "q" }), true},
		"removed":           {&halted, with(halted, func(c *ChainState) { c.Removed = true }), true},
	} {
		if got := ChainDue(c.before, c.after); got != c.want {
			t.Errorf("%s: ChainDue = %t, want %t", name, got, c.want)
		}
	}
}
