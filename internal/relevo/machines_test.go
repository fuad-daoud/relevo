package relevo

import (
	"context"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestStatusSaysHowTheOtherMachinesStand pins who is told what: `relevo status` lists the paired
// machines, and the bindings of others with --all. A named view, the status line and the report
// that a server and an agent read have neither.
func TestStatusSaysHowTheOtherMachinesStand(t *testing.T) {
	ctx := context.Background()
	rt, _ := laptopRuntime(t)
	now := baseTime.Add(time.Hour)
	rt.Now = func() time.Time { return now }
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	pair, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.MachinePair(now, otherMachine, "laptop", keys.MarshalPublic(pair.Public, ""))
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Private().Tx(func(tx *db.Tx) error {
		for _, id := range []string{otherMachine, "01HALFJOINED"} {
			if err := tx.PeerPut(db.Peer{Machine: id, PairedAt: now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.PeerSynced(otherMachine, db.PeerSync{SyncedAt: now.Add(-3 * time.Minute), Behind: 2, Version: 1}, nil); err != nil {
		t.Fatal(err)
	}
	all, err := ScopedStatus(ctx, rt, Scope{All: true})
	if err != nil || len(all.Machines) != 1 || all.Machines[0].Name != "laptop" || all.Machines[0].SyncedAgo != "3m" || all.Machines[0].Behind != 2 {
		t.Errorf("with --all the machines are %+v, %v", all.Machines, err)
	}
	if len(all.Elsewhere) != 1 || all.Elsewhere[0].Name != "laptop/webshop" || all.Elsewhere[0].Round != 1 || len(all.Bindings) != 0 {
		t.Errorf("with --all the bindings elsewhere are %+v, and here %+v", all.Elsewhere, all.Bindings)
	}
	if rep, err := ScopedStatus(ctx, rt, Scope{}); err != nil || len(rep.Machines) != 1 || rep.Elsewhere != nil {
		t.Errorf("without --all: %+v, %+v, %v", rep.Machines, rep.Elsewhere, err)
	}
	named, namedErr := ScopedStatus(ctx, rt, Scope{Named: true, All: true})
	line, lineErr := MasterMindStatus(ctx, rt, "mm")
	plain, plainErr := Status(ctx, rt)
	if namedErr != nil || lineErr != nil || plainErr != nil {
		t.Fatal(namedErr, lineErr, plainErr)
	}
	if n := len(named.Machines) + len(named.Elsewhere) + len(line.Machines) + len(line.Elsewhere) + len(plain.Machines) + len(plain.Elsewhere); n != 0 {
		t.Errorf("a named view, the status line or a plain report name other machines: %+v %+v %+v", named, line, plain)
	}

	// One that is known from its rows alone goes by its id.
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	if _, err := raw.Exec(`DELETE FROM machine WHERE id = ?`, otherMachine); err != nil {
		t.Fatal(err)
	}
	if got, err := elsewhere(d); err != nil || len(got) != 1 || got[0].Name != otherMachine+"/webshop" {
		t.Errorf("without a name: %+v, %v", got, err)
	}
	for _, table := range []string{"machine", "binding"} {
		if _, err := raw.Exec(`ALTER TABLE ` + table + ` RENAME TO gone_` + table); err != nil {
			t.Fatal(err)
		}
		if _, err := elsewhere(d); err == nil {
			t.Errorf("without the table %s nothing is said", table)
		}
	}
	if _, err := MachineStatuses(d, now); err == nil {
		t.Error("machines that cannot be read are none")
	}
	if rep := MachineReport(rt); rep.Machines != nil {
		t.Errorf("the machine's report names %+v", rep.Machines)
	}
}

// TestAStatusDoesNotFailForTheOtherMachines breaks what it reads of them.
func TestAStatusDoesNotFailForTheOtherMachines(t *testing.T) {
	rt, _ := laptopRuntime(t)
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbtest.RawOpen(t, db.PrivatePath(d.Dir())).Exec(`DROP TABLE peer`); err != nil {
		t.Fatal(err)
	}
	if rep, err := ScopedStatus(context.Background(), rt, Scope{All: true}); err != nil || rep.Machines != nil || len(rep.Elsewhere) != 1 {
		t.Errorf("status = %+v, %v", rep, err)
	}
	empty := Runtime{Store: store.New(t.TempDir())}
	rep, err := ScopedStatus(context.Background(), empty, Scope{All: true})
	if err != nil || rep.Machines != nil || rep.Elsewhere != nil {
		t.Errorf("a machine without data = %+v, %v", rep, err)
	}
}
