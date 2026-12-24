package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Manifest names everything a server holds of one round. A server gives it only once
// nothing writes the round any more, and deletes the round only after a client has
// confirmed this very list.
type Manifest struct {
	// Binding is the server's record id. A name may be used again, the id may not.
	Binding  string    `json:"binding"`
	Round    int       `json:"round"`
	ClosedAt time.Time `json:"closed_at"`
	// Row is the round as the history shows it, and Events its log entries in order.
	// Neither says anything about delivery, so a confirmation changes neither.
	Row    json.RawMessage   `json:"row,omitempty"`
	Events []json.RawMessage `json:"events,omitempty"`
	Files  []ManifestFile    `json:"files,omitempty"`
	// Old is what an older relevo said otherwise of a round from before the conversion.
	// The machine that collects it keeps it with the manifest and reads none of it.
	Old json.RawMessage `json:"old,omitempty"`
	// Commits are the round's own, oldest first, and DirtyCommit holds what it left
	// uncommitted, empty when it left nothing.
	Commits     []string `json:"commits,omitempty"`
	DirtyCommit string   `json:"dirty_commit,omitempty"`
}

// ManifestFile is one file of the round, by its name there and the SHA-256 of its
// contents.
type ManifestFile struct {
	Name  string    `json:"name"`
	Hash  string    `json:"hash"`
	Bytes int64     `json:"bytes"`
	MTime time.Time `json:"mtime"`
}

// Hash is what a client confirms. Both sides compute it from their own copy, so it
// must not depend on how the manifest was written down: times are compared in UTC and
// marshalling takes the spaces out of the raw parts. A manifest whose raw parts are not
// JSON has the empty hash, which nobody can confirm.
func (m Manifest) Hash() string {
	m.ClosedAt = m.ClosedAt.UTC()
	files := make([]ManifestFile, len(m.Files))
	for i, f := range m.Files {
		f.MTime = f.MTime.UTC()
		// Bytes that are no UTF-8 arrive as replacement characters, which some Go
		// versions write down in another way than the bytes themselves.
		f.Name = string([]rune(f.Name))
		files[i] = f
	}
	m.Files = files
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// UnconfirmedRound is one closed round the server still waits for a machine to
// collect.
type UnconfirmedRound struct {
	// Binding is the server's record id, which the round's routes take in place of the
	// name: the binding may be gone from the server's live list by now, and another may
	// have its name.
	Binding  string    `json:"binding"`
	Name     string    `json:"name"`
	Round    int       `json:"round"`
	ClosedAt time.Time `json:"closed_at"`
	// ClientInstallation and ClientBindingID are the copy of the machine that asked for
	// the binding. Another machine with the same key leaves the round to it.
	ClientInstallation string `json:"client_installation,omitempty"`
	ClientBindingID    string `json:"client_binding_id,omitempty"`
	// HandedOver is set on a round of a client that is lost, which the server's admin gave
	// to this one, and on every round of /v1/history. The machine that collects one may
	// have no binding that asked for it.
	HandedOver *HandedOver `json:"handed_over,omitempty"`
}

// HandedOver is what a machine needs to make its own binding for a round that it never
// asked for.
type HandedOver struct {
	// RepoID names the repository, by which the machine finds its clone of it.
	RepoID  string `json:"repo_id"`
	Role    string `json:"role,omitempty"`
	Shape   string `json:"shape,omitempty"`
	Feature string `json:"feature,omitempty"`
	Ticket  string `json:"ticket,omitempty"`
}

// UnconfirmedRounds is the answer to GET /v1/unconfirmed, the oldest round first, and to
// GET /v1/history, by binding and number.
type UnconfirmedRounds struct {
	Rounds []UnconfirmedRound `json:"rounds"`
}

// ConfirmRequest says that every machine of the sender's owner holds all of a round, so
// that the server may delete it.
type ConfirmRequest struct {
	// Manifest is the hash of the manifest they hold. Any other than the one the server
	// would give now confirms nothing.
	Manifest string `json:"manifest"`
}

// The codes a round's collection is refused with.
const (
	// CodeRoundNotSettled says something of the round may still be written. Asking
	// again later is right.
	CodeRoundNotSettled Code = "round_not_settled"
	// CodeManifestChanged says the round is not the one that was confirmed any more:
	// take its manifest again.
	CodeManifestChanged Code = "manifest_changed"
)

// RoundHeadRef keeps the commits of one round and RoundWorkRef what it left
// uncommitted. They are named by the server's record id on both sides, so neither a
// new binding of the same name nor a branch that is rewritten or deleted takes them
// away.
func RoundHeadRef(bindingID string, round int) string {
	return fmt.Sprintf("%shead-%d", RoundRefs(bindingID), round)
}

func RoundWorkRef(bindingID string, round int) string {
	return fmt.Sprintf("%swork-%d", RoundRefs(bindingID), round)
}

// RoundRefs is the prefix of every ref that keeps a round of this binding.
func RoundRefs(bindingID string) string { return "refs/relevo/" + bindingID + "/" }
