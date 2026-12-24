package machinesync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// base is where the requests of an exchange are. The machine that connects makes all of them, as
// the other one may have no way to reach it.
const base = "/v1/sync/"

// pieceSize is how much of a file one message has. A cut costs no more than one.
const pieceSize = 4 << 20

// sizeHeader has the size of the whole file beside a piece of it.
const sizeHeader = "Relevo-Size"

// What a request can end with. The other machine gets the word of it and nothing else, since the
// text of an error can name a path.
var (
	errMalformed = errors.New("the request cannot be read")
	errNotFound  = errors.New("not found")
	// errAgain is an exchange that has to begin again: the other daemon started since, or what
	// the two compared is not so any more.
	errAgain = errors.New("the exchange has to begin again")
	// errGone is a file that the machine has no whole copy of.
	errGone = errors.New("that file is not here")
	// errRefused is a machine that is no peer: it was taken out, or its join did not finish.
	errRefused = errors.New("the two machines are not paired")
	// errClock is a request that was refused for its time.
	errClock = errors.New("the clocks of the two machines are too far apart")
	// errUnshown is a peer that claims an entry of this machine and cannot show it.
	errUnshown = errors.New("it names a change of this machine that this machine did not sign")
	errVersion = errors.New("the two machines speak different sync versions")
	// errAway is a machine that cannot be reached, which is no failure.
	errAway      = errors.New("it cannot be reached")
	errBadAnswer = errors.New("it did not give a valid answer")
	errThere     = errors.New("it failed at its own work, and the log of its daemon says why")
)

const (
	codeAgain    remote.Code = "start_again"
	codeGone     remote.Code = "gone"
	codeInternal remote.Code = "internal"
)

var refusals = []struct {
	err    error
	status int
	code   remote.Code
}{
	{errMalformed, http.StatusBadRequest, remote.CodeInvalid},
	{errNotFound, http.StatusNotFound, remote.CodeNotFound},
	{errGone, http.StatusNotFound, codeGone},
	{errAgain, http.StatusConflict, codeAgain},
	{errRefused, http.StatusUnauthorized, remote.CodeNotEnrolled},
	{errThere, http.StatusInternalServerError, codeInternal},
	// Only the listener refuses with this one, before a request comes here.
	{errClock, http.StatusUnauthorized, remote.CodeStale},
}

// refusalOf is what an error is sent as. What is no refusal is the word for a failure here.
func refusalOf(err error) (status int, body remote.ErrorBody) {
	for _, r := range refusals {
		if errors.Is(err, r.err) {
			return r.status, remote.ErrorBody{Code: r.code, Message: r.err.Error()}
		}
	}
	return refusalOf(errThere)
}

func errorOf(raw []byte) error {
	var body remote.ErrorBody
	if json.Unmarshal(raw, &body) == nil {
		for _, r := range refusals {
			if r.code == body.Code {
				return r.err
			}
		}
	}
	return errBadAnswer
}

// lists is how a machine says what it has. Each side sends one, and the exchange goes on when both
// compared the other's.
type lists struct {
	Version int       `json:"version"`
	Now     time.Time `json:"now"`
	Heads   []head    `json:"heads"`
	// Ask says what the answering machine misses to compare the two: askHashes or askOwn. The
	// other one asks again with it, as only that one makes requests.
	Ask string `json:"ask,omitempty"`
	// Hashes is the sender's hash at each number the other one said, empty where it has none.
	Hashes []head `json:"hashes,omitempty"`
	// Own is the last entry the sender has of the other one's list, after one with the hash Prev.
	Own  *line  `json:"own,omitempty"`
	Prev []byte `json:"prev,omitempty"`
	// OldCopy is that the answering machine found one of the two to be an old copy.
	OldCopy bool `json:"old_copy,omitempty"`
	// Wanted are files that the answering machine has lost.
	Wanted []need `json:"wanted,omitempty"`
}

const (
	askHashes = "hashes"
	askOwn    = "own"
)

type head struct {
	List    string `json:"list"`
	Machine string `json:"machine,omitempty"`
	Key     string `json:"key,omitempty"`
	Number  int64  `json:"number"`
	Hash    []byte `json:"hash"`
}

func headOf(h changes.Head) head {
	return head{List: h.List, Machine: h.Machine, Key: h.PublicKey, Number: h.Number, Hash: h.Hash[:]}
}

func headsOf(in []changes.Head) []head {
	out := make([]head, 0, len(in))
	for _, h := range in {
		out = append(out, headOf(h))
	}
	return out
}

// maxLists and maxNumber are far more than the owner has machines, and than one of them makes
// changes. Their product is still a number that can be counted to.
const (
	maxLists  = 1 << 10
	maxNumber = 1 << 50
)

func headsFrom(in []head) ([]changes.Head, error) {
	if len(in) > maxLists {
		return nil, errMalformed
	}
	out := make([]changes.Head, 0, len(in))
	for _, h := range in {
		if h.Number < 1 || h.Number > maxNumber || len(h.Hash) != sha256.Size {
			return nil, errMalformed
		}
		out = append(out, changes.Head{List: h.List, Machine: h.Machine, PublicKey: h.Key, Number: h.Number, Hash: [32]byte(h.Hash)})
	}
	return out, nil
}

// canBeLost says whether these can be all the files that a machine looks for.
func canBeLost(in []need) bool {
	return len(in) <= MaxWanted && !slices.ContainsFunc(in, func(n need) bool { return !filestore.IsHash(n.Hash) })
}

// line is an entry on its way. Its value is bytes and not JSON inside JSON, which would be written
// in another way than what its machine signed.
type line struct {
	List      string   `json:"list"`
	Number    int64    `json:"number"`
	At        string   `json:"at"`
	Kind      string   `json:"kind"`
	Key       string   `json:"key"`
	Value     []byte   `json:"value"`
	Files     []string `json:"files,omitempty"`
	Hash      []byte   `json:"hash"`
	Signature []byte   `json:"signature"`
}

func lineOf(e changes.Entry) line {
	return line{
		List: e.List, Number: e.Number, At: entry.FormatTime(e.At), Kind: string(e.Kind), Key: e.Key,
		Value: e.Value, Files: e.Files, Hash: e.Hash[:], Signature: e.Signature,
	}
}

func linesOf(in []changes.Entry) []line {
	out := make([]line, 0, len(in))
	for _, e := range in {
		out = append(out, lineOf(e))
	}
	return out
}

func (l line) entry() (changes.Entry, error) {
	at, err := entry.ParseTime(l.At)
	if err != nil || len(l.Hash) != sha256.Size {
		return changes.Entry{}, errMalformed
	}
	return changes.Entry{
		List: l.List, Number: l.Number, At: at, Kind: changes.Kind(l.Kind), Key: l.Key,
		Value: l.Value, Files: l.Files, Hash: [32]byte(l.Hash), Signature: l.Signature,
	}, nil
}

// entriesAfter checks that these are entries of one list, one after the other from after on. What
// they say is Receive's to check.
func entriesAfter(in []line, list string, after int64) ([]changes.Entry, error) {
	out := make([]changes.Entry, 0, len(in))
	for i, l := range in {
		e, err := l.entry()
		if err != nil || e.List != list || e.Number != after+1+int64(i) {
			return nil, errMalformed
		}
		out = append(out, e)
	}
	return out, nil
}

// batch is entries of one list, in order. Gone are the files they name that the sender has not.
type batch struct {
	List    string   `json:"list,omitempty"`
	Entries []line   `json:"entries"`
	Gone    []string `json:"gone,omitempty"`
}

// taken is how far a list is after a batch, and what the rest of the batch needs first.
type taken struct {
	Number int64  `json:"number"`
	Needs  []need `json:"needs,omitempty"`
}

// need is a file that is missing, and how much of it is there already.
type need struct {
	Hash   string `json:"hash"`
	Offset int64  `json:"offset"`
}

// put is how far a file has arrived. Done is that it is stored.
type put struct {
	Offset int64 `json:"offset"`
	Done   bool  `json:"done"`
}

type place struct {
	List   string `json:"list"`
	Number int64  `json:"number"`
}

type hashAt struct {
	Hash []byte `json:"hash"`
}

// digest names the state of all lists, so that a machine can wait for the next one without the
// other one having to remember what it told.
func digest(heads []changes.Head) string {
	sum := sha256.New()
	for _, h := range slices.SortedFunc(slices.Values(heads), func(a, b changes.Head) int {
		if a.List < b.List {
			return -1
		}
		return 1
	}) {
		_, _ = fmt.Fprintf(sum, "%s %d %x\n", h.List, h.Number, h.Hash) // a hash takes every write
	}
	return hex.EncodeToString(sum.Sum(nil)[:16])
}
