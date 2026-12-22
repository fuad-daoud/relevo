package spawn

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
)

// TokenEnv is the variable a process carries its Token in. RELEVO_RUNNER beside it
// says which binding a runner works for, and every process below the runner keeps
// that one; the supervisor takes this one out before it starts the runner, so
// neither the runner nor anything it records can show it.
const TokenEnv = "RELEVO_RUNNER_TOKEN"

// Token is the secret name of one start. It prints as a placeholder, so a spec or a
// row in a log line or an error cannot show it.
type Token string

const hiddenToken = "(hidden)"

func (Token) String() string   { return hiddenToken }
func (Token) GoString() string { return hiddenToken }

// NewToken returns a token no other start has.
func NewToken() (Token, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("make a runner token: %w", err)
	}
	return Token(hex.EncodeToString(raw)), nil
}

// TokenQuery is one start whose process is looked for.
type TokenQuery struct {
	Token Token
	// Unit is the scope the start asked for, without its suffix; empty for none.
	Unit string
	// Site is what Site returned when the start was recorded.
	Site string
}

// TokenFinder is the optional half of a Runner that can find a process by the token
// it was started with. For a Runner that lacks it every answer is ErrRunnerUnknown.
type TokenFinder interface {
	// Site names the boot and the process namespace this relevo sees, empty where
	// the system tells neither.
	Site() string
	// FindByToken returns the process Start made for q, and never one below it that
	// has the same environment. False with no error means that no such process runs.
	// ErrRunnerUnknown means that it could not be told.
	FindByToken(ctx context.Context, q TokenQuery) (ProcHandle, bool, error)
}

// ErrRunnerUnknown reports that relevo cannot tell whether a process it may have
// started still runs. It is never the same as "it does not".
var ErrRunnerUnknown = errors.New("cannot tell whether the process runs")

// EndedPID stands for the pid of a process that ended before relevo learned it. No
// system gives it to a process: it is one above the largest pid of Linux, and macOS
// stays far below.
const EndedPID = 1 << 22
