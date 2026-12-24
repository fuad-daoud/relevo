package db

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// A chain's state and its events name the files they work on by where they lie: below the
// state folder of this machine, or of the server that ran the chain. Another machine finds
// them by what follows that folder, and has no business with the rest.

// stringRe matches each string of a JSON document, its quotes included. A quote stands
// nowhere else in one.
var stringRe = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// stateFileRe matches the absolute path of a chain's or a round's file. The store of the
// layer above lays them out, and the two must agree: .chains/<chain>/..., and
// <binding>/NNN-... or <binding>/out/NNN-....
var stateFileRe = regexp.MustCompile(`^(?:/|[A-Za-z]:/)(?:[^\n]*?/)?(\.chains/[^\n]+|[^/\n]+/(?:out/)?[0-9]{3,}-[^\n]+)$`)

// withoutStateFolder returns a JSON document with the state folder cut off each string that
// is the path of a file in it.
func withoutStateFolder(doc []byte) []byte {
	return stringRe.ReplaceAllFunc(doc, func(quoted []byte) []byte {
		var s string
		if json.Unmarshal(quoted, &s) != nil {
			return quoted
		}
		m := stateFileRe.FindStringSubmatch(strings.ReplaceAll(s, `\`, "/"))
		if m == nil {
			return quoted
		}
		return encodeJSONString(m[1])
	})
}

// toldLabel is a project's label, made again where it was made from a remote that is not
// told as it is.
func (p projectFacts) toldLabel() string {
	switch told := entry.Remote(p.url); told {
	case p.url:
		return p.label
	case "":
		return ProjectLabel("", p.url)
	default:
		return ProjectLabel(told, "")
	}
}

// withToldRemote returns a binding's document with the remote of its repository as it is
// told, and without one that is not.
func withToldRemote(doc string) string {
	if !strings.Contains(doc, `"origin_url"`) {
		return doc
	}
	out, changed, ok := mapObject([]byte(doc), func(key string, val json.RawMessage) (json.RawMessage, bool) {
		if key != "repo_ref" {
			return val, false
		}
		ref, changed, ok := mapObject(val, toldRemoteIn)
		if !ok {
			return val, false
		}
		return ref, changed
	})
	if !ok || !changed {
		return doc
	}
	return string(out)
}

func toldRemoteIn(key string, val json.RawMessage) (json.RawMessage, bool) {
	var stored string
	if key != "origin_url" || json.Unmarshal(val, &stored) != nil {
		return val, false
	}
	switch told := entry.Remote(stored); told {
	case stored:
		return val, false
	case "":
		return nil, true
	default:
		return encodeJSONString(told), true
	}
}
