package db

import "testing"

// TestWithoutStateFolder pins which strings of a chain's documents lose the folder they lie
// in, and that everything else stays as it was written.
func TestWithoutStateFolder(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`["/home/ann/.local/state/relevo/.chains/shop/plan-1.md"]`:            `[".chains/shop/plan-1.md"]`,
		`["/home/ann/state/shop/001-diff.patch"]`:                             `["shop/001-diff.patch"]`,
		`["/home/ann/state/shop/out/012-reviewer/a/002-b.md"]`:                `["shop/out/012-reviewer/a/002-b.md"]`,
		`{"Log":"/s/shop/1000-check-001.log"}`:                                `{"Log":"shop/1000-check-001.log"}`,
		`["C:\\Users\\ann\\relevo\\shop\\out\\001-report.md"]`:                `["shop/out/001-report.md"]`,
		`{ "Command": "/usr/bin/make check",  "n": 1.0 }`:                     `{ "Command": "/usr/bin/make check",  "n": 1.0 }`,
		`["read /s/shop/001-report.md","shop/001-report.md","a \"/s/x/001-"]`: `["read /s/shop/001-report.md","shop/001-report.md","a \"/s/x/001-"]`,
		`["/s/shop/001-a\n/s/shop/001-b"]`:                                    `["/s/shop/001-a\n/s/shop/001-b"]`,
		``:                                                                    ``,
	} {
		if got := string(withoutStateFolder([]byte(in))); got != want {
			t.Errorf("withoutStateFolder(%s)\n got %s\nwant %s", in, got, want)
		}
	}
}

// TestWithoutLogPath pins that only the path of the gate's log leaves an entry, and that
// every other byte of it stays.
func TestWithoutLogPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`{"seq":1,"gate":{"log_path":"/s/001-gate.log","exit":1.0}}`: `{"seq":1,"gate":{"exit":1.0}}`,
		`{"gate":{"exit":0,"log_path":"/s/001-gate.log"},"seq":1}`:   `{"gate":{"exit":0},"seq":1}`,
		`{"gate":{"log_path":"/s/001-gate.log"}}`:                    `{"gate":{}}`,
		`{"gate":{"exit":0}, "payload":"a \"log_path\" <b>"}`:        `{"gate":{"exit":0}, "payload":"a \"log_path\" <b>"}`,
		`{"gate":null, "log_path":"kept"}`:                           `{"gate":null, "log_path":"kept"}`,
		`not json "log_path"`:                                        `not json "log_path"`,
	} {
		if got := withoutLogPath(in); got != want {
			t.Errorf("withoutLogPath(%s)\n = %s\nwant %s", in, got, want)
		}
	}
}
