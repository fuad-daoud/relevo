package store

// OwedHalt is one halt notification a binding still owes its MasterMind: the
// round the entry is filed under and the text it carries.
//
// It exists because the binding log's append can fail after a round has already
// been reported. The round close is committed to the log before the halt that
// follows it, so a failed halt entry cannot be retried by closing the round
// again; the close records what it owes here instead and a later tick writes it.
type OwedHalt struct {
	// Round is the round that closed, which is not the binding's current round:
	// a halt that fires after the advance is about the round that just ended.
	Round int `json:"round"`
	// Text is the halt reason as the binding records it, name-stripped.
	Text string `json:"text"`
}

// OwedChainClose is the close of a chain member's round: the facts the chain's engine
// builds the step_closed it awaits from. The close saves it on the binding, in its own
// transaction, because the chain is moved on after that and a relevo can die in between:
// no later tick closes the round again, so this is what a later one moves the chain by.
type OwedChainClose struct {
	// Body is the output as the close read it, before a reader's block is taken out of
	// the file: a later read would find no block.
	Body    []byte `json:"body,omitempty"`
	Path    string `json:"path,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	Stopped bool   `json:"stopped,omitempty"`
	// Note is the close's own note, folded into a non-done builder's reason
	// when its report names no source.
	Note string `json:"note,omitempty"`
	// Round is the round that closed. The caller advances the binding before
	// the chain moves, so the event names the round the step awaited.
	Round int `json:"round"`
	// DirtyCommit is the round's uncommitted-work snapshot commit, from the
	// pulled view the close was built on. "" says only that no fact was
	// carried; the gate decides for a tree this machine does not own.
	DirtyCommit string `json:"dirty_commit,omitempty"`
}
