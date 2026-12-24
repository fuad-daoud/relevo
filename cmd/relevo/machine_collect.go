package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
)

type machineCollectFlags struct {
	all    *bool
	asJSON *bool
}

func machineCollectFlagSet(fs *flag.FlagSet) *machineCollectFlags {
	return &machineCollectFlags{
		all:    fs.Bool("all", false, "collect from every server in the settings, every machine this one connects to, and this one"),
		asJSON: fs.Bool("json", false, "print what was collected as one document"),
	}
}

func cmdMachineCollect(args []string) error {
	fs := flag.NewFlagSet("relevo machine collect", flag.ContinueOnError)
	v := machineCollectFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *v.all == (fs.Arg(0) != "") || fs.NArg() > 1 {
		return fail(codeUsage, "machine collect wants the name of one server or machine, or --all")
	}
	p, rt, err := openMachines()
	if err != nil {
		return err
	}
	sources, err := historySources(p, rt, fs.Arg(0))
	if err != nil {
		return err
	}
	doc, failed := MachineCollectDoc{Sources: []MachineCollected{}}, false
	for _, from := range sources {
		got, err := relevo.CollectHistory(context.Background(), rt, from)
		one := machineCollectedOf(from.Name, got, err)
		failed = failed || one.Error != "" || len(one.Problems) > 0
		doc.Sources = append(doc.Sources, one)
		if !*v.asJSON {
			printCollected(os.Stdout, one)
		}
	}
	if *v.asJSON {
		if err := printDoc(doc); err != nil {
			return err
		}
	}
	if failed {
		return exitCodeErr{code: 1}
	}
	return nil
}

// historySources is where old rounds can be collected from: the servers, the machines that
// this one can connect to, and this machine, which may have been a server. A name is of all
// that have it, and no name is all of them.
func historySources(p *pairing.Pairing, rt relevo.Runtime, name string) ([]relevo.HistorySource, error) {
	machines, err := p.Machines()
	if err != nil {
		return nil, err
	}
	self, err := p.Self()
	if err != nil {
		return nil, err
	}
	settings, err := rt.Config.Load()
	if err != nil {
		return nil, err
	}
	d, err := rt.Store.DB()
	if err != nil {
		return nil, err
	}
	var out []relevo.HistorySource
	for _, server := range slices.Sorted(maps.Keys(settings.Servers)) {
		if name == "" || name == server {
			out = append(out, relevo.HistorySource{Name: server, Keeper: client.History{Client: client.New(settings.Servers, self.Key, time.Now)}})
		}
	}
	for _, m := range machines {
		if name != "" && name != m.Name && name != m.ID {
			continue
		}
		from, ok := machineSource(m, self.Key, d, rt.Store.Root())
		if ok {
			out = append(out, from)
		} else if name != "" && len(out) == 0 {
			return nil, refusal.New("this machine does not connect to %s; its old rounds are collected there, with `relevo machine collect --all`", orDash(m.Name))
		}
	}
	if len(out) == 0 && name != "" {
		return nil, refusal.New("no server and no machine is called %s; `relevo config server list` and `relevo machine list` name them", name)
	}
	return out, nil
}

func machineSource(m pairing.Machine, key keys.Keypair, d *db.DB, root string) (from relevo.HistorySource, ok bool) {
	switch {
	case m.State == pairing.This:
		return relevo.HistorySource{Name: m.Name, Keeper: historyOf(d, root), Here: true}, true
	case m.State != pairing.Paired || !m.Dials:
		return from, false
	}
	at := remote.Servers{m.Name: {URL: "https://" + m.Address, Fingerprint: m.Fingerprint, Audience: pairing.Audience(m.ID)}}
	return relevo.HistorySource{Name: m.Name, Keeper: client.History{Client: client.New(at, key, time.Now)}}, true
}

func printCollected(w io.Writer, c MachineCollected) {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(w, c.Name+": "+format+"\n", args...) } // as fmt.Printf
	if c.Held > 0 {
		say("%s collected; it may delete them", roundCount(c.Held))
	}
	if c.Waiting > 0 {
		say("%s collected; it keeps them until %s has them too, so run this again after that", roundCount(c.Waiting), strings.Join(c.WaitingFor, " and "))
	}
	for _, l := range c.Left {
		say("%s left there: %s", roundCount(l.Rounds), l.Reason)
	}
	for _, p := range c.Problems {
		say("round %d of %s: %s", p.Round, p.Binding, p.Reason)
	}
	switch {
	case c.Error != "":
		say("%s", c.Error)
	case c.Held+c.Waiting+len(c.Left)+len(c.Problems) == 0:
		say("no old rounds")
	}
}

func roundCount(n int) string {
	if n == 1 {
		return "1 round"
	}
	return fmt.Sprintf("%d rounds", n)
}
