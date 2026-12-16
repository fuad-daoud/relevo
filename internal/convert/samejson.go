package convert

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// sameJSON reports whether two stored documents say the same: key order,
// spacing and how a number is written do not count. A text that is not one
// JSON value, or names a key twice, is the same only as itself. So is one with
// invalid UTF-8 or half a surrogate pair: decoding makes U+FFFD of each, and
// texts that differ would look alike.
func sameJSON(a, b string) bool {
	if a == b {
		return true
	}
	if !decodesWhole(a) || !decodesWhole(b) {
		return false
	}
	x, errX := parseJSON(a)
	y, errY := parseJSON(b)
	return errX == nil && errY == nil && sameValue(x, y)
}

// decodesWhole reports whether decoding text replaces none of its characters.
func decodesWhole(text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' {
			continue
		}
		unit, ok := escapedUnit(text[i:])
		if !ok {
			i++ // what is escaped may be a backslash itself
			continue
		}
		i += escapeLen - 1
		if !utf16.IsSurrogate(unit) {
			continue
		}
		next, ok := escapedUnit(text[i+1:])
		if !ok || utf16.DecodeRune(unit, next) == utf8.RuneError {
			return false
		}
		i += escapeLen
	}
	return true
}

const escapeLen = len(`\u0000`)

// escapedUnit reads the \u escape that text begins with.
func escapedUnit(text string) (rune, bool) {
	if len(text) < escapeLen || text[0] != '\\' || text[1] != 'u' {
		return 0, false
	}
	unit, err := strconv.ParseUint(text[2:escapeLen], 16, 16)
	return rune(unit), err == nil
}

var errRepeatedKey = errors.New("a key is named twice")

func parseJSON(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the value")
	}
	return v, nil
}

// parseValue reads one value token by token. Decoding into a map would keep
// the last of two equal keys and hide the first.
func parseValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		object := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name, _ := key.(string)
			if _, ok := object[name]; ok {
				return nil, errRepeatedKey
			}
			if object[name], err = parseValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return object, err
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			v, err := parseValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token()
		return list, err
	}
	return tok, nil
}

func sameValue(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, sameValue)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, sameValue)
	case json.Number:
		b, ok := b.(json.Number)
		return ok && sameNumber(a.String(), b.String())
	}
	// The kinds left compare with ==, which a map or a list in b would panic on
	// only if a were one too.
	return a == b
}

// maxExactFloat is the whole number below which every one has its own float64.
const maxExactFloat = 1 << 53

// sameNumber reports whether two texts name one stored number. The old engine
// and Go write the same decimal differently (1e-07 and 0.0000001, 0.10 and
// 0.1), so decimals are compared as the float64 both stand for. Whole numbers
// are compared digit by digit, because large ones share a float64.
func sameNumber(a, b string) bool {
	x, errX := strconv.ParseFloat(a, 64)
	y, errY := strconv.ParseFloat(b, 64)
	if errX != nil || errY != nil {
		return a == b
	}
	i, wholeA := new(big.Int).SetString(a, 10)
	j, wholeB := new(big.Int).SetString(b, 10)
	switch {
	case wholeA && wholeB:
		return i.Cmp(j) == 0
	case wholeA || wholeB:
		return x == y && x < maxExactFloat && x > -maxExactFloat
	}
	return x == y
}
