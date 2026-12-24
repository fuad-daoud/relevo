package upgrade

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// preflightStub writes an executable script standing in for a candidate
// binary's `daemon --preflight`: it prints out and exits code.
func preflightStub(t *testing.T, out string, code int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relevo")
	script := "echo " + shellQuote(out) + "; exit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return path
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// TestPreflightTakesOnlyACandidateThatKnowsTheStores pins which builds a running
// daemon may become: one that says it keeps its data where this one does.
func TestPreflightTakesOnlyACandidateThatKnowsTheStores(t *testing.T) {
	for _, tc := range []struct {
		name    string
		out     string
		code    int
		wantErr string
	}{
		{name: "a build that knows the stores", out: "ok v0.28.0 " + StoresCapability},
		{name: "an older build", out: "ok v0.27.3 split=1", wantErr: StoresCapability},
		{name: "a build that prints nothing", wantErr: StoresCapability},
		{name: "a failing preflight carries its first line", out: "relevo: bad policy", code: 1, wantErr: "bad policy"},
		{name: "a failing preflight that says nothing", code: 3, wantErr: "exit status 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Preflight(context.Background(), preflightStub(t, tc.out, tc.code))
			if tc.wantErr == "" && err != nil {
				t.Fatalf("preflight = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("preflight = %v, want an error carrying %q", err, tc.wantErr)
			}
		})
	}
}
