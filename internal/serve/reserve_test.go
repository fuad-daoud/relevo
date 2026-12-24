package serve

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/policy"
)

// reservedForOneRound answers what the server reserves for one running
// default-seat builder, read the way every view and the pass read it.
func reservedForOneRound(srv *Server) int64 {
	c := census{RunningRounds: []runningRound{{PID: 1, Base: seatBuilderBase, Burst: seatBuilderBurst}}}
	budget, k, _ := srv.admissionInputs(c.RunningRounds)
	return srv.buildersViewFor(c, budget, k).ReservedBytes
}

// TestTheReserveHoldsTwoBurstsWhateverRanBefore pins that the reserve is a
// rule, not a measurement: a server whose disk holds a day of minutes with five
// rounds peaking together reserves what a server with no such file does, and a
// tick leaves that file as it found it.
func TestTheReserveHoldsTwoBurstsWhateverRanBefore(t *testing.T) {
	env := setupTestEnv(t, func(cfg *Config) {
		cfg.MaxBuilders = 8
	})
	const want = seatBuilderBase + 2*seatBuilderBurst
	if got := reservedForOneRound(env.srv); got != want {
		t.Fatalf("reserved = %d with no file, want %d", got, want)
	}

	type sample struct {
		Count int       `json:"count"`
		At    time.Time `json:"at"`
	}
	now := time.Now()
	var samples []sample
	for i := range 24 * 60 {
		samples = append(samples, sample{Count: 5, At: now.Add(time.Duration(i-24*60) * time.Minute)})
	}
	before, err := json.Marshal(samples)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.srv.cfg.Root, "costs", "k-history.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, before, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := reservedForOneRound(env.srv); got != want {
		t.Errorf("reserved = %d with a history of fives, want %d", got, want)
	}

	resp, body := sendRound(t, env, env.kp, env.clientDir, env.repoID, env.headSHA, "api", "# Plan A")
	requireCreated(t, resp, body, "api")
	if err := env.srv.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("a tick with a round running rewrote the old history file")
	}
}

// TestOneSeatReservesOneBurst pins the cap on the reserve: a server whose two
// caps add up to one seat can never see two rounds peak together.
func TestOneSeatReservesOneBurst(t *testing.T) {
	builders, planners := 1, 0
	env := setupTestEnv(t, func(cfg *Config) {
		cfg.Policy = policy.Policy{Serve: &policy.ServePolicy{MaxBuilders: &builders, MaxPlanners: &planners}}
	})
	if seats := env.srv.cap() + env.srv.plannerCap(); seats != 1 {
		t.Fatalf("caps add up to %d seats, want 1", seats)
	}
	if got, want := reservedForOneRound(env.srv), int64(seatBuilderBase+seatBuilderBurst); got != want {
		t.Errorf("reserved = %d, want one burst, %d", got, want)
	}
}

// TestOneBuilderAndOnePlannerReserveTwoBursts pins that the cap on the reserve
// counts planners too: on the smallest server a policy allows, the one builder
// and the one planner can still peak together.
func TestOneBuilderAndOnePlannerReserveTwoBursts(t *testing.T) {
	builders, planners := 1, 1
	env := setupTestEnv(t, func(cfg *Config) {
		cfg.Policy = policy.Policy{Serve: &policy.ServePolicy{MaxBuilders: &builders, MaxPlanners: &planners}}
	})
	if b, p := env.srv.cap(), env.srv.plannerCap(); b != 1 || p != 1 {
		t.Fatalf("caps = %d builders and %d planners, want 1 and 1", b, p)
	}
	if got, want := reservedForOneRound(env.srv), int64(seatBuilderBase+2*seatBuilderBurst); got != want {
		t.Errorf("reserved = %d, want two bursts, %d", got, want)
	}
}
