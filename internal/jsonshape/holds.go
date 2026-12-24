package jsonshape

import "encoding/json"

// Holds reports whether a JSON value sets anything: null, an empty text, and an
// object or a list with nothing but those in it do not. A value that does not
// decode counts as set, since somebody wrote it.
func Holds(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return true
	}
	return holds(v)
}

func holds(v any) bool {
	switch val := v.(type) {
	case nil:
		return false
	case string:
		return val != ""
	case []any:
		for _, item := range val {
			if holds(item) {
				return true
			}
		}
		return false
	case map[string]any:
		for _, item := range val {
			if holds(item) {
				return true
			}
		}
		return false
	}
	return true
}
