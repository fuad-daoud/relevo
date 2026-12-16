package relevo

import (
	"errors"

	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

// ErrNoArtifact is a rel naming no file RoundArtifacts lists. ReadArtifact
// wraps it, so a caller can tell "no such artifact" from a read failure.
var ErrNoArtifact = errors.New("no such artifact")

// RoundArtifacts lists round's artifact files, sorted output first, then
// summary.md, then by Rel. output is the reader's output rel, or "" when the
// caller only needs a total. A name that is not live lists what was saved of
// the binding that left the live list last.
func RoundArtifacts(rt Runtime, name string, round int, actor, output string) ([]view.ArtifactFile, error) {
	return view.RoundArtifacts(rt.Store, name, round, actor, output)
}

// ReadArtifact returns one artifact's bytes; rel must be one RoundArtifacts
// lists. A ".." and any unlisted rel answer ErrNoArtifact.
func ReadArtifact(rt Runtime, name string, round int, actor, rel string) ([]byte, error) {
	return liveFiles(rt, name).readArtifact(round, actor, rel)
}

// OutputFile is the rel a reader round's final message is saved under: the
// actor's resolved output label plus ".md".
func OutputFile(rt Runtime, b store.Binding) string {
	return readerOutputLabel(rt, b) + ".md"
}
