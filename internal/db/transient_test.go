package db

import (
	"errors"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/wire"
)

// TestMapBusyReadsTheExtendedCode pins that the code alone decides: the text of
// a rebuilt error need not say the database is locked.
func TestMapBusyReadsTheExtendedCode(t *testing.T) {
	if err := mapBusy(wire.NewError(1, 517, 517, "busy")); !errors.Is(err, ErrBusy) {
		t.Errorf("mapBusy of an extended busy code = %v, want ErrBusy", err)
	}
}

func TestIsTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil",
			err:  nil,
			want: false,
		},
		{
			name: "err-busy",
			err:  ErrBusy,
			want: true,
		},
		{
			name: "wire-busy-code-5",
			err:  wire.NewError(1, 5, 5, "busy"),
			want: true,
		},
		{
			name: "wire-io-code-10",
			err:  wire.NewError(1, 10, 10, "disk I/O error: quota exceeded"),
			want: true,
		},
		{
			name: "wire-extended-io-write-code-778",
			err:  wire.NewError(1, 778, 778, "disk I/O error (778)"),
			want: true,
		},
		{
			name: "wire-extended-busy-snapshot-code-517",
			err:  wire.NewError(1, 517, 517, "busy"),
			want: true,
		},
		{
			name: "err-not-found",
			err:  ErrNotFound,
			want: false,
		},
		{
			name: "err-newer-schema",
			err:  ErrNewerSchema,
			want: false,
		},
		{
			name: "wire-constraint-code-19",
			err:  wire.NewError(1, 19, 19, "constraint failed"),
			want: false,
		},
		{
			name: "plain-generic",
			err:  errors.New("something went wrong"),
			want: false,
		},
		{
			name: "refusal",
			err:  &wire.Refusal{Code: wire.RefuseRestarting},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransient(tc.err); got != tc.want {
				t.Errorf("IsTransient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
