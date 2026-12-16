package convert

import "testing"

func TestSameJSON(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"key order and spacing", `{"a":1,"b":[1,2]}`, ` { "b" : [1, 2], "a" : 1 } `, true},
		{"escapes", `{"a":"é<"}`, `{"a":"é<"}`, true},
		{"a small decimal", `{"c":0.0000001}`, `{"c":1e-07}`, true},
		{"a trailing zero", `0.10`, `0.1`, true},
		{"more digits than a float has", `0.1`, `0.1000000000000000055511151231257827`, true},
		{"two decimals", `0.1`, `0.2`, false},
		{"decimals one step apart", `0.3`, `0.30000000000000004`, false},
		{"a whole number written as a decimal", `12`, `12.0`, true},
		{"large whole numbers one apart", `9007199254740993`, `9007199254740992`, false},
		{"a large whole number and a decimal", `9007199254740993`, `9007199254740992.0`, false},
		{"a whole number too large for any float", `1` + zeros(400), `1` + zeros(400), true},
		{"two numbers too large for any float", `1` + zeros(400), `2` + zeros(400), false},
		{"an escaped slash", `"\/"`, `"/"`, true},
		{"invalid text and what decoding makes of it", "\"\xff\"", `"\ufffd"`, false},
		{"two invalid texts", "\"\xff\"", "\"\xfe\"", false},
		{"invalid text in a key", "{\"\xff\":1}", "{\"\xfe\":1}", false},
		{"equal text that is invalid", "\"\xff\"", "\"\xff\"", true},
		{"two halves of a pair", `"\ud800"`, `"\udfff"`, false},
		{"half a pair before a letter", `"\ud800a"`, `"\ufffda"`, false},
		{"half a pair before a whole character", `"\ud800\u0061"`, `"\ufffda"`, false},
		{"a pair the wrong way round", `"\udc00\ud800"`, `"\ufffd\ufffd"`, false},
		{"a whole pair", `"\ud83d\ude00!"`, `"\uD83D\uDE00\u0021"`, true},
		{"a whole pair and its character", `"\ud83d\ude00"`, "\"\U0001F600\"", true},
		{"a backslash before what looks like half a pair", `"\\ud800\u0061"`, `"\\ud800a"`, true},
		{"the replacement character itself", `"\ufffd"`, "\"\ufffd\"", true},
		{"an escape cut short", `"\u12"`, `"\u12" `, false},
		{"array order", `[1,2]`, `[2,1]`, false},
		{"a key more", `{"a":1}`, `{"a":1,"b":null}`, false},
		{"null and false", `null`, `false`, false},
		{"a number and its text", `1`, `"1"`, false},
		{"an object and a list", `{}`, `[]`, false},
		{"a list and an object", `[]`, `{}`, false},
		{"a key named twice", `{"a":1,"a":2}`, `{"a":2}`, false},
		{"equal text that names a key twice", `{"a":1,"a":2}`, `{"a":1,"a":2}`, true},
		{"equal text that is no JSON", `{`, `{`, true},
		{"text that is no JSON", `{`, `{ `, false},
		{"two values", `1 2`, `1 2 `, false},
		{"a list cut short", `[1`, `[1 `, false},
		{"an object cut short", `{"a":`, `{"a": `, false},
		{"a key that is none", `{1:2}`, `{1: 2}`, false},
	} {
		if got := sameJSON(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: sameJSON = %v, want %v", tc.name, got, tc.want)
		}
		if got := sameJSON(tc.b, tc.a); got != tc.want {
			t.Errorf("%s, the other way: sameJSON = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func zeros(n int) string {
	out := make([]byte, n)
	for i := range out {
		out[i] = '0'
	}
	return string(out)
}
