package relevo

import (
	"context"
	"errors"
	"testing"

	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// saving runs a start of b as production does: b is on record, the state lock is held,
// and what the start returns is saved before the lock goes.
func saving(rt Runtime, b store.Binding, start func(*store.Tx) (store.Binding, error)) (got store.Binding, err error) {
	err = rt.Store.WithLock(func(tx *store.Tx) error {
		if err := tx.Save(b); err != nil {
			return err
		}
		if got, err = start(tx); err != nil {
			return err
		}
		return tx.Save(got)
	})
	return got, err
}

func startSaved(rt Runtime, b store.Binding, prompt string, allowYolo bool) (store.Binding, error) {
	return saving(rt, b, func(tx *store.Tx) (store.Binding, error) {
		return startRound(context.Background(), rt, tx, b, prompt, allowYolo)
	})
}

func resumeSaved(rt Runtime, b store.Binding, sessionID, prompt string, allowYolo bool) (store.Binding, error) {
	return saving(rt, b, func(tx *store.Tx) (store.Binding, error) {
		return resumeRound(context.Background(), rt, tx, b, sessionID, prompt, allowYolo)
	})
}

// startSavedCheck is startSaved for the check a client asks for.
func startSavedCheck(rt Runtime, b store.Binding, req remote.CreateCheckRequest) (run *store.CheckRun, err error) {
	_, err = saving(rt, b, func(tx *store.Tx) (store.Binding, error) {
		next := b
		run, err = startServedCheck(context.Background(), rt, tx, b, req)
		next.CheckRun = run
		return next, err
	})
	return run, err
}

func savedCheckStep(t *testing.T, rt Runtime, b store.Binding) (next store.Binding, changed bool) {
	t.Helper()
	next, err := saving(rt, b, func(tx *store.Tx) (store.Binding, error) {
		next, changed = servedCheckStep(context.Background(), rt, tx, b)
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return next, changed
}

// withCheckedBinding gives spec the lock and a binding its process can be recorded for.
// fn returns the run to save, nil for one that is over.
func withCheckedBinding(t *testing.T, rt Runtime, spec gateProcSpec, fn func(gateProcSpec) *store.GateRun) {
	t.Helper()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("checked")
		if errors.Is(err, store.ErrNotFound) {
			b = store.Binding{Name: "checked", CWD: t.TempDir(), Round: 1, State: store.StateActive}
			err = tx.Save(b)
		}
		if err != nil {
			return err
		}
		spec.Tx = tx
		spec.Intent = func(run store.GateRun) launch.Intent {
			open := b
			open.GateRun = &run
			return launch.Intent{Part: store.PartGate, Binding: open}
		}
		b.GateRun = fn(spec)
		return tx.Save(b)
	}); err != nil {
		t.Fatal(err)
	}
}

func startCheckProc(t *testing.T, rt Runtime, spec gateProcSpec) (run store.GateRun, rec *store.GateRecord, err error) {
	t.Helper()
	withCheckedBinding(t, rt, spec, func(spec gateProcSpec) *store.GateRun {
		if run, rec, err = startGateProc(context.Background(), rt, spec, 0); run.PID == 0 {
			return nil
		}
		return &run
	})
	return run, rec, err
}

func advanceCheckProc(t *testing.T, rt Runtime, run store.GateRun, spec gateProcSpec) (next *store.GateRun, done bool, rec *store.GateRecord, err error) {
	t.Helper()
	withCheckedBinding(t, rt, spec, func(spec gateProcSpec) *store.GateRun {
		next, done, rec, err = advanceGateProc(context.Background(), rt, run, spec)
		return next
	})
	return next, done, rec, err
}
