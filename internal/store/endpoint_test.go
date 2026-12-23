package store

import (
	"reflect"
	"testing"
)

func TestWithoutProcessKeepsIdentity(t *testing.T) {
	t.Parallel()
	e := Endpoint{AgentName: "x-builder", Kind: "agy", Mode: ModeHeadless, PID: 7, StartedAt: 9, LogPath: "/l", StreamRound: 3, StreamOffset: 99}
	want := Endpoint{AgentName: "x-builder", Kind: "agy", Mode: ModeHeadless, StreamRound: 3, StreamOffset: 99}
	if got := e.WithoutProcess(); !reflect.DeepEqual(got, want) {
		t.Errorf("WithoutProcess = %+v, want %+v", got, want)
	}
}
