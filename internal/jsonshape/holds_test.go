package jsonshape

import "testing"

func TestHolds(t *testing.T) {
	for raw, want := range map[string]bool{
		``: false, `null`: false, `""`: false, `{}`: false, `[]`: false,
		`{"webhooks":[]}`: false, `{"shared":{"a":[[""]]},"local":null}`: false,
		`"x"`: true, `0`: true, `false`: true, `[null,"x"]`: true,
		`{"webhooks":[{"url":"https://example.com"}]}`: true,
		`{"state_changed":[["/bin/true"]]}`:            true,
		`{not json`:                                    true,
	} {
		if got := Holds([]byte(raw)); got != want {
			t.Errorf("Holds(%s) = %v, want %v", raw, got, want)
		}
	}
}
