package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShippedFileBytes(t *testing.T) {
	for _, name := range []string{
		"opencode-plugin/package.json",
		"opencode-plugin/server.ts",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ShippedFileBytes("opencode", name)
			if err != nil {
				t.Fatalf("ShippedFileBytes(opencode, %s): %v", name, err)
			}
			base := strings.TrimPrefix(name, "opencode-plugin/")
			want, err := os.ReadFile(filepath.Join("opencodeplugin", base))
			if err != nil {
				t.Fatalf("os.ReadFile(opencodeplugin/%s): %v", base, err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("ShippedFileBytes(opencode, %s) = %d bytes, want the %d bytes of opencodeplugin/%s", name, len(got), len(want), base)
			}
		})
	}

	if _, err := ShippedFileBytes("opencode", "opencode-plugin/nope.ts"); !errors.Is(err, ErrNoAgentDoc) {
		t.Errorf("unknown name: err = %v, want ErrNoAgentDoc", err)
	}
	if _, err := ShippedFileBytes("claude", "opencode-plugin/package.json"); !errors.Is(err, ErrNoAgentDoc) {
		t.Errorf("non-opencode kind: err = %v, want ErrNoAgentDoc", err)
	}
	if _, err := ShippedFileBytes("nope", "opencode-plugin/package.json"); !errors.Is(err, ErrNoAgentDoc) {
		t.Errorf("unknown kind: err = %v, want ErrNoAgentDoc", err)
	}
}

func TestInstallRetiredFile(t *testing.T) {
	const rel = ".config/opencode/plugins/relevo/tui.tsx"
	const full = "/home/u/" + rel
	body := []byte("export default {};\n")
	sum := sha256.Sum256(body)
	recorded := map[string]string{rel: hex.EncodeToString(sum[:])}
	// A failed read returns no bytes, so only the error can keep a file whose
	// recorded hash is that of nothing.
	emptySum := sha256.Sum256(nil)
	recordedEmpty := map[string]string{rel: hex.EncodeToString(emptySum[:])}

	tests := []struct {
		name      string
		files     map[string][]byte
		manifest  map[string]string
		readErr   error
		removeErr error
		opts      InstallOptions
		want      InstallOutcome // "" is no row
		wantGone  bool
	}{
		{name: "relevo's copy is removed without opting the plugin in",
			files: map[string][]byte{full: body}, manifest: recorded, want: OutcomeRemoved, wantGone: true},
		{name: "an edited copy is kept",
			files: map[string][]byte{full: []byte("// mine\n")}, manifest: recorded, want: OutcomeKeptRetired},
		{name: "an edited copy is kept under Force",
			files: map[string][]byte{full: []byte("// mine\n")}, manifest: recorded,
			opts: InstallOptions{Force: true, Files: true}, want: OutcomeKeptRetired},
		{name: "an unreadable copy is kept",
			files: map[string][]byte{full: body}, manifest: recordedEmpty, readErr: errors.New("permission denied"), want: OutcomeKeptRetired},
		{name: "a dry run leaves relevo's copy",
			files: map[string][]byte{full: body}, manifest: recorded, opts: InstallOptions{DryRun: true}, want: OutcomeWouldRemove},
		{name: "a failed removal is a per-file error",
			files: map[string][]byte{full: body}, manifest: recorded, removeErr: errors.New("read-only"), want: OutcomeError},
		{name: "a single-role install does not look",
			files: map[string][]byte{full: body}, manifest: recorded, opts: InstallOptions{Role: "plan-executor"}},
		{name: "an absent file is a no-op", manifest: recorded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := freshEnv()
			env.manifest, env.readErr, env.removeErr = maps.Clone(tc.manifest), tc.readErr, tc.removeErr
			maps.Copy(env.files, tc.files)
			tc.opts.Kind = "opencode"
			results, err := Install(env, tc.opts)
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			var got InstallOutcome
			for _, r := range results {
				if r.Path == rel {
					got = r.Outcome
				}
			}
			if got != tc.want {
				t.Errorf("outcome = %q, want %q", got, tc.want)
			}
			if _, ok := env.files[full]; len(tc.files) > 0 && ok == tc.wantGone {
				t.Errorf("file still there = %v, want %v", ok, !tc.wantGone)
			}
			if !tc.wantGone && len(env.removes) != 0 {
				t.Errorf("removed %v, want nothing removed", env.removes)
			}
		})
	}
}

// A machine whose database was replaced has no manifest entry for the file, so
// the index alone must recognise the last copy relevo shipped.
func TestRetiredFileIsKnownWithoutAManifest(t *testing.T) {
	const lastShipped = "89ada0327b7a1b8e4298c10f6c6e94ca67acc1f94e4abcc9fac4782679e57d82"
	h, _ := Lookup("opencode")
	if len(h.Retired) != 1 {
		t.Fatalf("Retired = %+v, want the one panel file", h.Retired)
	}
	f := h.Retired[0]
	if !f.isRelevoSHA(nil, lastShipped) {
		t.Errorf("isRelevoSHA(%s) = false, want the last shipped %s recognised", lastShipped, f.Path)
	}
	if f.isRelevoSHA(nil, strings.Repeat("ab", 32)) {
		t.Error("isRelevoSHA of an unknown sha = true, want false")
	}
}
