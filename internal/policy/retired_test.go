package policy

import (
	"slices"
	"strings"
	"testing"
)

// TestRetiredNotifyLoads pins that a policy still carrying notify parses
// whatever the key holds, keeps its other knobs, and earns no typo warning, while
// the write guard still sees the key.
func TestRetiredNotifyLoads(t *testing.T) {
	for _, value := range []string{
		`{"webhooks":[{"url":"https://example.com/x","format":"slack","events":["state_changed:needs_you"]}]}`,
		`{"webhooks":[{"url":"ftp://nowhere","format":"teams","events":["frobnicated"]}]}`,
		`["not an object"]`, `"text"`, `null`, `{}`,
	} {
		body := `{"max_switches":3,"notify":` + value + `}`
		p, warnings := loadWarnings(t, body)
		if len(warnings) != 0 {
			t.Errorf("%s: warnings = %v, want none", body, warnings)
		}
		if p.MaxSwitches == nil || *p.MaxSwitches != 3 {
			t.Errorf("%s: max_switches = %v, want 3", body, p.MaxSwitches)
		}
		if got := UnknownKeys([]byte(body)); !slices.Equal(got, []string{"notify"}) {
			t.Errorf("UnknownKeys(%s) = %v, want notify", body, got)
		}
	}
}

func TestRetiredMatchesWholeKeys(t *testing.T) {
	for path, want := range map[string]bool{
		"notify": true, "notify.webhooks": true, "notifyx": false, "max_switches": false, "": false,
		"serve.isolation": true, "serve.isolation_image": true, "serve.isolation_shared_logins": true,
		"serve": false, "serve.max_builders": false,
	} {
		if got := Retired(path); got != want {
			t.Errorf("Retired(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestHoldsNotify(t *testing.T) {
	for raw, want := range map[string]bool{
		``: false, `{}`: false, `{"notify":null}`: false, `{"notify":{"webhooks":[]}}`: false,
		`{"notify":{"webhooks":[{"url":"https://example.com"}]}}`: true, `{"notify":"x"}`: true,
	} {
		if got := HoldsNotify([]byte(raw)); got != want {
			t.Errorf("HoldsNotify(%s) = %v, want %v", raw, got, want)
		}
	}
}

// TestRetiredIsolationLoadsAndRefusesToServe pins both halves of a stored
// serve.isolation: the policy loads whatever the keys hold, its other knobs
// intact, so the owner can reach the command that removes the setting; and a
// server refuses to start unless the value plainly asks for nothing.
func TestRetiredIsolationLoadsAndRefusesToServe(t *testing.T) {
	for _, tc := range []struct{ serve, refused string }{
		{`"isolation":"user","isolation_shared_logins":true`, `"user"`},
		{`"isolation":"container","isolation_image":"relevo-builder:local"`, `"container"`},
		{`"isolation":"container"`, `"container"`},
		{`"isolation":"host"`, `"host"`},
		{`"isolation":"None"`, `"None"`},
		{`"isolation":7`, `7`},
		{`"isolation":["user"]`, `["user"]`},
		{`"isolation":"none"`, ""},
		{`"isolation":""`, ""},
		{`"isolation":null`, ""},
		{`"isolation_image":"relevo-builder:local"`, ""},
		{`"isolation_shared_logins":true`, ""},
		{`"max_planners":1`, ""},
	} {
		body := `{"serve":{"max_builders":3,` + tc.serve + `}}`
		p, warnings := loadWarnings(t, body)
		if len(warnings) != 0 {
			t.Errorf("%s: warnings = %v, want none", body, warnings)
		}
		if p.MaxBuildersOrDefault() != 3 {
			t.Errorf("%s: max_builders = %d, want 3", body, p.MaxBuildersOrDefault())
		}
		err := p.RefuseIsolation()
		if tc.refused == "" {
			if err != nil {
				t.Errorf("%s: RefuseIsolation() = %v, want nil", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "policy.serve.isolation is "+tc.refused+",") {
			t.Errorf("%s: RefuseIsolation() = %v, want it to name the setting and %s", body, err, tc.refused)
			continue
		}
		// What removing the setting costs has to be in the text, so that nobody
		// reads the refusal as "the protection is always on".
		for _, want := range []string{"the same unix user as the server", "one client's round can read another client's files"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: RefuseIsolation() = %v, want it to say %q", body, err, want)
			}
		}
	}
	if p, _ := loadWarnings(t, `{"serve":{"Isolation":"user"}}`); p.RefuseIsolation() == nil {
		t.Error("a key in another case: RefuseIsolation() = nil, want a refusal, as every other policy key matches any case")
	}
	if err := (Policy{}).RefuseIsolation(); err != nil {
		t.Errorf("a policy with no serve block: RefuseIsolation() = %v, want nil", err)
	}
}
