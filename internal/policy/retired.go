package policy

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/jsonshape"
)

// retiredKeys are the key paths a stored policy may still carry and nothing
// reads. Parsing accepts any value under one, so an old policy keeps loading and
// its owner can take the key out with the ordinary commands.
var retiredKeys = []string{
	"notify", "serve.isolation", "serve.isolation_image", "serve.isolation_shared_logins",
}

// Retired reports whether path is a retired key or lies under one. UnknownKeys
// still lists them, which is what stops a write from adding one.
func Retired(path string) bool {
	for _, key := range retiredKeys {
		if path == key || strings.HasPrefix(path, key+".") {
			return true
		}
	}
	return false
}

// HoldsNotify reports whether a stored policy body still sets something under
// notify, which nothing reads.
func HoldsNotify(raw []byte) bool {
	var body struct {
		Notify json.RawMessage `json:"notify"`
	}
	return json.Unmarshal(raw, &body) == nil && jsonshape.Holds(body.Notify)
}

// storedIsolation returns the value a policy body sets at serve.isolation, as
// its JSON text, or "" when it asks for nothing: no value, null, "" and "none"
// all mean rounds run as the server's own user. Any other value, readable or
// not, is kept, so a setting nobody can read is never taken for "no protection
// asked".
func storedIsolation(raw []byte) string {
	var body struct {
		Serve struct {
			Isolation json.RawMessage `json:"isolation"`
		} `json:"serve"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Serve.Isolation) == 0 {
		return ""
	}
	var mode string
	if err := json.Unmarshal(body.Serve.Isolation, &mode); err == nil && (mode == "" || mode == "none") {
		return ""
	}
	return string(body.Serve.Isolation)
}

// RefuseIsolation is the error a server stops on when its policy asks for its
// rounds to run as another unix user or in a container, and nil otherwise.
// Starting anyway would drop a protection the owner believes is in place.
func (p Policy) RefuseIsolation() error {
	if p.isolation == "" {
		return nil
	}
	return fmt.Errorf("policy.serve.isolation is %s, but every round runs as the same unix user as the server, so one client's round can read another client's files; relevo serve will not start until you remove that setting", p.isolation)
}
