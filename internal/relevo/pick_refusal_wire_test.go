package relevo

import (
	"errors"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
)

func TestPickRefusalFromWireRebuildsTheTypedRefusal(t *testing.T) {
	t.Parallel()
	wire := func(status int, code remote.Code, msg string) error {
		return &client.HTTPError{Status: status, Body: remote.ErrorBody{Code: code, Message: msg}}
	}
	gated := `every candidate serving "builder" is gated: opencode/opencode/glm (rate-limited until cleared); name one with --candidate to bypass: every candidate serving the actor is gated`
	notServed := `candidate "sonnet" does not serve actor "builder" (its roles: []): no candidate serves actor`
	unknownActor := `unknown actor "nope" (known: [builder]): unknown actor`
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"all gated", wire(422, remote.CodeInvalid, gated), resolve.ErrAllGated},
		{"role not served", wire(422, remote.CodeInvalid, notServed), resolve.ErrRoleNotServed},
		{"unknown actor", wire(400, remote.CodeUnknownActor, unknownActor), resolve.ErrUnknownRole},
	}
	for _, tc := range cases {
		got := pickRefusalFromWire(tc.err)
		if !errors.Is(got, tc.want) {
			t.Errorf("%s: err = %v, want errors.Is(err, %v)", tc.name, got, tc.want)
		}
		var httpErr *client.HTTPError
		if !errors.As(tc.err, &httpErr) {
			continue
		}
		if tc.name == "unknown actor" {
			if !strings.Contains(got.Error(), httpErr.Body.Message) {
				t.Errorf("%s: err = %q, want it keeping the server's message", tc.name, got)
			}
			if !strings.Contains(got.Error(), "server's config") {
				t.Errorf("%s: err = %q, want it naming the server's config", tc.name, got)
			}
			continue
		}
		if got.Error() != httpErr.Body.Message {
			t.Errorf("%s: err = %q, want the server's message unchanged", tc.name, got)
		}
	}
	for _, other := range []error{
		wire(422, remote.CodeInvalid, "something else"),
		wire(500, "", gated),
		errors.New(gated),
	} {
		// Both directions: a wrap still matches one way, so a single
		// errors.Is would pass while the passthrough is broken.
		if got := pickRefusalFromWire(other); !errors.Is(got, other) || !errors.Is(other, got) {
			t.Errorf("pickRefusalFromWire(%v) = %v, want it unchanged", other, got)
		}
	}
}
