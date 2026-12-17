package convert

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// sameStored compares two cells. The old engine kept some numbers as text, and wrote
// decimals its own way, so a number is compared by its value.
func sameStored(got, want any) bool {
	if _, none := want.(noMoment); none {
		return false
	}
	if got == nil || want == nil {
		return got == want
	}
	a, numberA := cellString(got)
	b, numberB := cellString(want)
	if a == b {
		return true
	}
	if numberA || numberB {
		return equalNumbers(a, b)
	}
	return repairedFrom(a, b)
}

func cellString(v any) (text string, number bool) {
	switch v := v.(type) {
	case string:
		return v, false
	case []byte:
		return string(v), false
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true
	}
	return fmt.Sprint(v), true
}

// equalNumbers takes decimals as the doubles they are stored as, and whole numbers
// digit by digit, since two large ones can be one double.
func equalNumbers(a, b string) bool {
	x, okA := new(big.Rat).SetString(a)
	y, okB := new(big.Rat).SetString(b)
	if !okA || !okB {
		return false
	}
	if x.Cmp(y) == 0 {
		return true
	}
	if x.IsInt() && y.IsInt() {
		return false
	}
	f, _ := x.Float64()
	g, _ := y.Float64()
	return f == g
}

// repairedFrom reports whether got is want with the bytes that are no UTF-8
// replaced, which is the only change a text may have had.
func repairedFrom(got, want string) bool {
	return !utf8.ValidString(want) && utf8.ValidString(got) && squeezed(got) == squeezed(strings.ToValidUTF8(want, "�"))
}

// squeezed makes one replacement character of several in a row: a decoder writes one
// for each bad byte, and a repair one for all of them.
func squeezed(text string) string {
	for strings.Contains(text, "��") {
		text = strings.ReplaceAll(text, "��", "�")
	}
	return text
}

// repairedKey is how an old key that is no UTF-8 and the one made of it are both
// looked up. The columns of the two are compared after that.
func repairedKey(key string) string { return squeezed(strings.ToValidUTF8(key, "�")) }

// storedAs is an old text as a column holds it.
func storedAs(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	return repairedKey(text)
}

const yearOne = "0001-01-01T00:00:00.000Z"

// noMoment is an old text where a time belongs. No column can hold it.
type noMoment string

// moment is an old time as a column must hold it.
func moment(old any) any {
	text, _ := cellString(old)
	if old == nil || text == "" {
		return yearOne
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return noMoment(text)
	}
	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}

// momentOrNone is moment for a column that says with NULL that there was no time.
func momentOrNone(old any) any {
	if text, _ := cellString(old); old == nil || text == "" {
		return nil
	}
	return moment(old)
}

func textOrNone(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// document decodes a JSON text with its numbers as they are written. A key that is
// there twice is an error: one of its values could be lost unseen.
func document(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	v, err := documentValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one value")
	}
	return v, nil
}

func documentValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	open, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	object, list := map[string]any{}, []any{}
	for dec.More() {
		var name string
		if open == '{' {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name = key.(string) // the decoder allows nothing else there
			if _, twice := object[name]; twice {
				return nil, fmt.Errorf("the key %q is there twice", name)
			}
		}
		v, err := documentValue(dec)
		if err != nil {
			return nil, err
		}
		if open == '{' {
			object[name] = v
		} else {
			list = append(list, v)
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if open == '{' {
		return object, nil
	}
	return list, nil
}

func objectOf(text string) map[string]any {
	v, err := document(text)
	object, _ := v.(map[string]any)
	if err != nil {
		return nil
	}
	return object
}

// equalValues compares two decoded values: the order of keys does not count, nor how
// a number or a moment is written.
func equalValues(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			w, ok := b[k]
			if !ok || !equalValues(v, w) {
				return false
			}
		}
		return true
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !equalValues(a[i], b[i]) {
				return false
			}
		}
		return true
	case json.Number:
		b, ok := b.(json.Number)
		return ok && (a == b || equalNumbers(a.String(), b.String()))
	case string:
		b, ok := b.(string)
		return ok && (a == b || sameMoment(a, b) || repairedFrom(a, b) || repairedFrom(b, a) || strings.Contains(a+b, "�") && squeezed(a) == squeezed(b))
	}
	return reflect.DeepEqual(a, b)
}

func sameMoment(a, b string) bool {
	x, errX := time.Parse(time.RFC3339Nano, a)
	y, errY := time.Parse(time.RFC3339Nano, b)
	return errX == nil && errY == nil && x.Equal(y)
}

// equalTexts compares two JSON texts by value. Texts that are not JSON are equal only
// as they are.
func equalTexts(a, b string) bool {
	if a == b {
		return true
	}
	x, errX := document(a)
	y, errY := document(b)
	return errX == nil && errY == nil && equalValues(x, y)
}

// leaves lays a document out flat: each value that has no values below it, by its
// path.
func leaves(path string, v any, into map[string]any) {
	switch v := v.(type) {
	case map[string]any:
		for k, inner := range v {
			leaves(pathTo(path, k), inner, into)
		}
		if len(v) > 0 {
			return
		}
	case []any:
		for i, inner := range v {
			leaves(pathTo(path, strconv.Itoa(i)), inner, into)
		}
		if len(v) > 0 {
			return
		}
	}
	into[path] = v
}

func pathTo(path, key string) string { return strings.TrimPrefix(path+"."+key, ".") }

// saysNothing reports the values a document of today leaves out.
func saysNothing(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case bool:
		return !v
	case string:
		return v == "" || sameMoment(v, yearOne)
	case json.Number:
		return equalNumbers(v.String(), "0")
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}
