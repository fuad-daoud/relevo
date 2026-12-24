package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/mcp"
)

// eachTool calls every tool once.
func eachTool(v mcp.Verbs) map[string]error {
	ctx, out := context.Background(), map[string]error{}
	_, out["status"] = v.Status(ctx, "", mcp.StatusArgs{All: true})
	_, out["send"] = v.Send(ctx, "", mcp.SendArgs{Name: "no-such", File: "/none"})
	_, out["done"] = v.Done(ctx, "", mcp.DoneArgs{Name: "no-such"})
	_, out["show"] = v.Show(ctx, "", mcp.ShowArgs{Name: "no-such"})
	_, out["gate"] = v.Gate(ctx, "", mcp.GateArgs{})
	_, out["wait"] = v.Wait(ctx, "", mcp.WaitArgs{Name: "no-such"})
	return out
}

// TestTheToolsComeWithTheConversion has a session that was started before it. Its server
// answers from the start, starts nothing, and works as soon as the data is there.
func TestTheToolsComeWithTheConversion(t *testing.T) {
	starts := countStarts(t)
	root, same := oldData(t, oldfixture.Zen(t))
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status","arguments":{}}}` + "\n"
	stdout, _, err := runWithStdin(t, in, "mcp")
	if err != nil || !strings.Contains(string(stdout), `"serverInfo"`) || !strings.Contains(string(stdout), "run relevo convert in a shell") {
		t.Errorf("mcp = %s, %v", stdout, err)
	}

	var late *lateTools
	if _, _, err := captureOutput(t, func() (err error) { late, err = mcpToolsNow("opencode", ""); return err }); err != nil {
		t.Fatal(err)
	}
	for tool, err := range eachTool(late) {
		if !errors.Is(err, errToolsNotYet) {
			t.Errorf("%s = %v, want to be told what to do", tool, err)
		}
	}
	if got := late.notice(); got != "" {
		t.Errorf("the notice is %q", got)
	}
	same()
	if made, got := built(t, root), starts(); len(made) > 0 || len(got) > 0 {
		t.Errorf("it made %v and started %v", made, got)
	}

	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	after := eachTool(late)
	for tool, err := range after {
		if errors.Is(err, errToolsNotYet) {
			t.Errorf("%s still does not work", tool)
		}
	}
	if after["status"] != nil {
		t.Errorf("status = %v", after["status"])
	}
	if late.opened == nil {
		t.Error("each call opens the tools again")
	}
	_ = late.notice()
}

func TestToolsThatCannotBeOpenedSayWhy(t *testing.T) {
	broken := errors.New("broken")
	for name, late := range map[string]*lateTools{
		"looking": {needed: func() (bool, error) { return false, broken }},
		"opening": {needed: func() (bool, error) { return false, nil }, open: func() (openedTools, error) { return openedTools{}, broken }},
	} {
		if _, err := late.tools(); !errors.Is(err, broken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
