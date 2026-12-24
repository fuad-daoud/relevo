package db

import (
	"bytes"
	"encoding/json"
)

func encodeJSONString(s string) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimSpace(buf.Bytes())
}

// mapObject applies fn to each member of one JSON object, in order, and
// re-emits the object with the members' raw text otherwise untouched. A member that fn
// answers nil for is left out. ok is
// false when raw is not one object.
func mapObject(raw []byte, fn func(key string, val json.RawMessage) (json.RawMessage, bool)) (out []byte, changed, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false, false
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for dec.More() {
		keyTok, err := dec.Token()
		key, isStr := keyTok.(string)
		if err != nil || !isStr {
			return nil, false, false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false, false
		}
		next, did := fn(key, val)
		changed = changed || did
		if next == nil {
			continue
		}
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		buf.Write(encodeJSONString(key))
		buf.WriteByte(':')
		buf.Write(next)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false, false
	}
	buf.WriteByte('}')
	return buf.Bytes(), changed, true
}

// relabelDoc rewrites the labels that are not nil in a binding's document. Every other
// key keeps its position and its exact number text, which a decode into map[string]any
// would not: it turns integers into float64. A document that names no repository stays
// without one.
func relabelDoc(raw []byte, url, feature, ticket *string) []byte {
	if url != nil {
		out, changed, ok := mapObject(raw, func(key string, val json.RawMessage) (json.RawMessage, bool) {
			if key != "repo_ref" {
				return val, false
			}
			return setString(val, "origin_url", *url)
		})
		if ok && changed {
			raw = out
		}
	}
	if feature != nil {
		raw, _ = setString(raw, "feature", *feature)
	}
	if ticket != nil {
		raw, _ = setString(raw, "ticket", *ticket)
	}
	return raw
}

// setString sets one text member of a JSON object, at the end when it has none.
// changed is false when the bytes would not move or raw is not one JSON object.
func setString(raw []byte, key, val string) (out []byte, changed bool) {
	enc := encodeJSONString(val)
	seen := false
	out, mapped, ok := mapObject(raw, func(k string, v json.RawMessage) (json.RawMessage, bool) {
		if k != key {
			return v, false
		}
		seen = true
		return enc, !bytes.Equal(v, enc)
	})
	switch {
	case !ok:
		return raw, false
	case seen:
		return out, mapped
	}
	sep := ","
	if bytes.Equal(out, []byte("{}")) {
		sep = ""
	}
	out = append(out[:len(out)-1:len(out)-1], sep...)
	out = append(append(out, encodeJSONString(key)...), ':')
	return append(append(out, enc...), '}'), true
}
