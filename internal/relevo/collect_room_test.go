package relevo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/policy"
)

// refusedForRoom collects from zen and requires that it ends with one problem about the
// file name of round 1, which status shows at once, and that nothing is confirmed.
func refusedForRoom(t *testing.T, rt Runtime, k *keptServer, name, short string) {
	t.Helper()
	if n, err := CollectServer(context.Background(), rt, "zen"); err == nil || n != 0 {
		t.Fatalf("CollectServer = %d, %v, want it refused", n, err)
	}
	rep, err := Status(context.Background(), rt)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Uncollected) != 1 {
		t.Fatalf("status tells %+v, want one problem", rep.Uncollected)
	}
	p := rep.Uncollected[0]
	if p.Server != "zen" || p.Binding != "api" || p.Round != 1 || !strings.HasPrefix(p.Reason, name+": ") ||
		!strings.Contains(p.Reason, " is "+short+" GB short") {
		t.Errorf("status tells %+v, want %s of round 1 and that %s GB are missing", p, name, short)
	}
	if len(k.confirmed) != 0 {
		t.Errorf("confirmed %+v", k.confirmed)
	}
}

// TestNothingIsFetchedWithoutRoomForIt pins a disk that is too small for a round's file
// and the minimum that stays free: no byte of it comes, a person is told what is missing,
// and the round comes once there is room.
func TestNothingIsFetchedWithoutRoomForIt(t *testing.T) {
	t.Parallel()
	none := 0
	for _, tc := range []struct {
		name         string
		pol          policy.Policy
		free, enough uint64
		short        string
	}{
		{"under the minimum", policy.Policy{}, 2 << 30, 5<<30 + 22, "3.1"},
		// The report is 11 bytes: as many to come, as many to store, and 5 GB.
		{"one byte less than it takes", policy.Policy{}, 5<<30 + 21, 5<<30 + 22, "0.1"},
		{"no minimum", policy.Policy{DiskMinFreeGB: &none}, 21, 22, "0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, k, _ := keptRound(t)
			free := tc.free
			rt.Policy, rt.DiskFree = tc.pol, func(path string) (uint64, error) {
				if path != rt.Store.StoresDir() {
					t.Errorf("free space asked of %s, want the folder the files go to", path)
				}
				return free, nil
			}
			k.manifest.Files = k.manifest.Files[:1]
			refusedForRoom(t, rt, k, "001-report.md", tc.short)
			if n := countCalls(k.fakeRemote, "RoundContent:"); n != 0 {
				t.Errorf("%d fetches without room", n)
			}
			free = tc.enough
			if n, err := CollectServer(context.Background(), rt, "zen"); n != 1 || err != nil {
				t.Fatalf("with just enough room = %d, %v, want the round", n, err)
			}
			if ok, err := rt.Store.HasSaved(k.manifest.Files[0].Hash); !ok || err != nil {
				t.Errorf("HasSaved = %v, %v, want the report here", ok, err)
			}
		})
	}
}

// TestAFileStopsWhenTheDiskFillsMeanwhile takes the room away while a large file comes:
// it stops before the minimum is used up, and goes on from there with room again.
func TestAFileStopsWhenTheDiskFillsMeanwhile(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	k.add("001-builder/big.bin", bytes.Repeat([]byte("0123456789abcdef"), 4<<16))
	big := k.manifest.Files[len(k.manifest.Files)-1]
	k.contentFunc = func(hash string, from int64) (io.ReadCloser, error) {
		// Nothing but a Reader, so that it is copied in pieces like a connection.
		return io.NopCloser(struct{ io.Reader }{bytes.NewReader(k.blobs[hash][from:])}), nil
	}
	fetched := func() int { return countCalls(k.fakeRemote, "RoundContent:") }
	filled, asked := true, 0
	rt.DiskFree = func(string) (uint64, error) {
		if fetched() < len(k.manifest.Files) || !filled {
			return 1 << 62, nil
		}
		asked++
		return 5 << 30, nil
	}
	refusedForRoom(t, rt, k, big.Name, "0.1")
	if asked != 1 {
		t.Errorf("asked %d times on a full disk, want it to end at the first", asked)
	}
	p, err := rt.Store.Arriving(big.Hash, big.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if p.Offset() == 0 || p.Offset() >= roomCheckedEvery {
		t.Errorf("%d bytes came, want less than between two looks, and some", p.Offset())
	}
	filled = false
	if n, err := CollectServer(context.Background(), rt, "zen"); n != 1 || err != nil {
		t.Fatalf("with room again = %d, %v, want the round", n, err)
	}
	requireCollected(t, rt, k, b.Repo)
	if p, err := rt.Store.CollectProblems(); err != nil || len(p) != 0 {
		t.Errorf("problems = %+v, %v, want none", p, err)
	}
}

// TestARoundIsFetchedOnlyWhenAllOfItFits has room for each file of a round and not for
// both: they arrive together before the first is stored, so none may begin. What arrived
// before takes no room again.
func TestARoundIsFetchedOnlyWhenAllOfItFits(t *testing.T) {
	t.Parallel()
	const size = 4096
	for here, enough := range []uint64{size/2 + size, size + size} {
		rt, k, _ := keptRound(t)
		none, free := 0, uint64(size+size/2+size-1)
		rt.Policy = policy.Policy{DiskMinFreeGB: &none}
		rt.DiskFree = func(string) (uint64, error) { return free, nil }
		k.manifest.Files = nil
		k.add("001-a.bin", bytes.Repeat([]byte("a"), size))
		k.add("001-b.bin", bytes.Repeat([]byte("b"), size/2))
		k.add("001-c.bin", bytes.Repeat([]byte("b"), size/2)) // the same contents come once

		refusedForRoom(t, rt, k, "001-a.bin", "0.1")
		if n := countCalls(k.fakeRemote, "RoundContent:"); n != 0 {
			t.Errorf("%d fetches without room for the round", n)
		}
		f := k.manifest.Files[here]
		p, err := rt.Store.Arriving(f.Hash, f.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Write(k.blobs[f.Hash]); err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		free = enough
		if n, err := CollectServer(context.Background(), rt, "zen"); n != 1 || err != nil {
			t.Errorf("with %s here already = %d, %v, want the round", f.Name, n, err)
		}
	}
}

// TestASizeThatWrapsAroundFindsNoRoom names the largest size there is, twice.
func TestASizeThatWrapsAroundFindsNoRoom(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	k.manifest.Files = k.manifest.Files[:2]
	for i := range k.manifest.Files {
		k.manifest.Files[i].Bytes = math.MaxInt64
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); n != 0 || err == nil || !strings.Contains(err.Error(), "GB short") {
		t.Errorf("CollectServer = %d, %v, want no room", n, err)
	}
	if n := countCalls(k.fakeRemote, "RoundContent:"); n != 0 {
		t.Errorf("%d fetches without room", n)
	}
}

// TestUnreadableFreeSpaceStopsNoRound pins that a machine that cannot measure its disk
// collects all the same.
func TestUnreadableFreeSpaceStopsNoRound(t *testing.T) {
	t.Parallel()
	rt, _, _ := keptRound(t)
	rt.DiskFree = func(string) (uint64, error) { return 0, errors.New("no statfs here") }
	if n, err := CollectServer(context.Background(), rt, "zen"); n != 1 || err != nil {
		t.Errorf("CollectServer = %d, %v, want the round", n, err)
	}
}
