package view

// This file holds the statusline's chain row: the synthetic row that stands in
// for a chain in place of its members'. It lives apart from statusline.go
// because that file is at the project's size cap.

// statusLineRowOfChain builds the statusline row that stands in for a
// chain: one entry per chain in place of its members' rows. The chain has no
// round and no candidate, so those cells stay empty and the clock keeps the
// "--" every row without a round shows.
func statusLineRowOfChain(b BindingStatus) StatusLineRow {
	display := b.Display
	status, tone := display, "quiet"
	switch display {
	case "ACTIVE":
		tone = "phase"
	case "NEEDS YOU":
		tone = "needs"
	}
	actor := actorOf(b, "chain")
	mid := "chain " + b.Name + " · " + ChainSegment(*b.Chain)
	// The stranded member's name rides with the chain's own middle: it is the
	// only row the roll-up leaves for that member, so naming it here is what
	// keeps an uncollected payload from being invisible until someone opens
	// every member by hand.
	if pending := ChainPendingSegment(*b.Chain); pending != "" {
		mid += " · " + pending
	}
	row := StatusLineRow{
		Name:     b.Name,
		Chain:    mid,
		Display:  display,
		NeedsYou: display == "NEEDS YOU",
		Actor:    actor,
		Clock:    "--",
		Status:   status,
		Tone:     tone,
		Reason:   b.Detail,

		ChainProgress: chainProgressOf(*b.Chain),
	}
	if tone == "needs" {
		row.Next = chainHaltNext(b.Name, b.Detail, *b.Chain)
	}
	return row
}
