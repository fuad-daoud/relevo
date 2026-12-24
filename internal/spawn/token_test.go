package spawn

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestATokenIsNeverPrinted goes through the ways a spec or a query gets into a log line
// or an error without anybody meaning to show the token.
func TestATokenIsNeverPrinted(t *testing.T) {
	t.Parallel()
	token, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	spec, query := ProcSpec{Token: token}, TokenQuery{Token: token, Unit: "u"}
	var log strings.Builder
	logger := slog.New(slog.NewTextHandler(&log, nil))
	logger.Info("start", "token", token, "spec", spec, "query", query)
	for what, text := range map[string]string{
		"a log line": log.String(),
		"%v":         fmt.Sprintf("%v %v %v", token, spec, query),
		"%+v":        fmt.Sprintf("%+v %+v %+v", token, spec, query),
		"%#v":        fmt.Sprintf("%#v %#v %#v", token, spec, query),
		"%s and %q":  fmt.Sprintf("%s %q", token, token),
		"an error":   fmt.Errorf("%v: %w", query, errors.New("x")).Error(),
	} {
		if strings.Contains(text, string(token)) || !strings.Contains(text, hiddenToken) {
			t.Errorf("%s = %q, want %s in the token's place", what, text, hiddenToken)
		}
	}
}

func TestNoTwoTokensAreTheSame(t *testing.T) {
	t.Parallel()
	a, aerr := NewToken()
	b, berr := NewToken()
	if aerr != nil || berr != nil || len(a) != 32 || a == b {
		t.Errorf("NewToken gave %d and %d characters, same %t, %v %v", len(a), len(b), a == b, aerr, berr)
	}
}
