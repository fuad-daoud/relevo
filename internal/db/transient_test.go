package db

import (
	"errors"
	"testing"
)

// TestMapBusyReadsTheExtendedCode pins that the code alone decides: the text need
// not say the database is locked.
func TestMapBusyReadsTheExtendedCode(t *testing.T) {
	if err := mapBusy(codedError(517)); !errors.Is(err, ErrBusy) {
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
			name: "busy-code-5",
			err:  codedError(5),
			want: true,
		},
		{
			name: "io-code-10",
			err:  codedError(10),
			want: true,
		},
		{
			name: "extended-io-write-code-778",
			err:  codedError(778),
			want: true,
		},
		{
			name: "extended-busy-snapshot-code-517",
			err:  codedError(517),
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
			name: "constraint-code-19",
			err:  codedError(19),
			want: false,
		},
		{
			name: "plain-generic",
			err:  errors.New("something went wrong"),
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

func TestConstraintMapsToErrInvalid(t *testing.T) {
	for _, code := range []int{19, 2067} {
		err := mapMasterMindKey(codedError(code))
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("mapMasterMindKey(code %d) = %v, want ErrInvalid", code, err)
		}
	}
	fallback := mapMasterMindKey(errors.New("UNIQUE constraint failed: mastermind.session_id"))
	if !errors.Is(fallback, ErrInvalid) {
		t.Errorf("text fallback = %v, want ErrInvalid", fallback)
	}
}
