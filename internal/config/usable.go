package config

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/account"
)

// The stored settings are the newest edit of each item, and two machines can edit two items
// so that each is sound and both together are not: one removes an agent while the other makes
// an actor of it. Neither edit may win over the other by its order of arrival, so both are
// stored, and whoever reads the settings leaves out what does not fit the rest.
//
// A write made here is checked more strictly. What a person writes must fit, and only an
// item that did not fit before and that they left alone is passed over.

// leftOut is an item that the settings have and nothing can use.
type leftOut struct {
	sec   Section
	name  string
	value json.RawMessage
	why   error
}

func (l leftOut) warning() string {
	if errors.Is(l.why, account.ErrNoDirectory) {
		return fmt.Sprintf("%s is not used: %v; give it one here to use it", itemKey(l.sec, l.name), account.ErrNoDirectory)
	}
	return fmt.Sprintf("%s is not used: %v", itemKey(l.sec, l.name), l.why)
}

// decodeUsable is decodeDoc of everything in doc that fits together. What is left out is in
// the warnings. It fails where not even the sections that are edited as a whole can be read.
func decodeUsable(doc Doc) (Loaded, error) {
	fits, left := usable(doc)
	L, err := decodeDoc(fits)
	if err != nil {
		return Loaded{}, err
	}
	for _, l := range left {
		L.Warnings = append(L.Warnings, l.warning())
	}
	return L, nil
}

// itemOrder is the sections of items so that what an item names comes before it.
var itemOrder = []Section{Servers, Repos, Candidates, Agents, Accounts, Actors}

// usable returns doc without the items that do not fit the rest of it, and those items. An
// item that is broken by itself is none of them: no write leaves one, so the store is damaged
// and the document comes back as it is, for the reader to fail on.
func usable(doc Doc) (Doc, []leftOut) {
	doc, left := withoutLoginless(doc)
	if _, err := decodeDoc(doc); err == nil {
		return doc, left
	}
	out := copyDoc(doc)
	for _, sec := range itemOrder {
		delete(out, sec)
	}
	if _, err := decodeDoc(out); err != nil {
		return doc, left
	}
	for _, sec := range itemOrder {
		body, ok := doc[sec]
		if !ok {
			continue
		}
		out[sec] = body
		if _, err := decodeDoc(out); err == nil {
			continue
		}
		items, err := splits(sec, body)
		if err != nil {
			return doc, left
		}
		var fit itemList
		for _, it := range items {
			if validItem(sec, it.name, it.value) != nil {
				return doc, left
			}
			out[sec] = joins(sec, fit.with(it.name, it.value))
			if _, err := decodeDoc(out); err != nil {
				left = append(left, leftOut{sec, it.name, it.value, err})
				continue
			}
			fit = fit.with(it.name, it.value)
		}
		out[sec] = joins(sec, fit)
	}
	return out, left
}

// withoutLoginless takes out the accounts whose directory nobody gave on this machine, which
// every account of another machine is at first.
func withoutLoginless(doc Doc) (Doc, []leftOut) {
	items, err := splits(Accounts, doc[Accounts])
	if len(doc[Accounts]) == 0 || err != nil {
		return doc, nil
	}
	var left []leftOut
	var fit itemList
	for _, it := range items {
		_, err := Validate(Accounts, joins(Accounts, itemList{it}))
		if errors.Is(err, account.ErrNoDirectory) {
			left = append(left, leftOut{Accounts, it.name, it.value, err})
			continue
		}
		fit = append(fit, it)
	}
	if len(left) == 0 {
		return doc, nil
	}
	out := copyDoc(doc)
	out[Accounts] = joins(Accounts, fit)
	return out, left
}

// passedOver is what already did not fit before a write. It is read before the write touches
// this machine's layer, or an account whose directory the write takes away would look like
// one that never had any.
func passedOver(t docReader, doc Doc) []leftOut {
	merged, err := mergedDoc(t, doc)
	if err != nil {
		return nil // what is broken now is no reason to keep it so
	}
	_, left := usable(merged)
	return left
}

// judged returns the document that a write has to be valid as: merged without the items that
// already did not fit and are still the same.
func judged(merged Doc, left []leftOut) Doc {
	if len(left) == 0 {
		return merged
	}
	out := copyDoc(merged)
	for _, l := range left {
		items, err := splits(l.sec, out[l.sec])
		if len(out[l.sec]) == 0 || err != nil {
			continue // the validation that follows says what is wrong
		}
		if value := items.get(l.name); value != nil && sameValue(value, l.value) {
			out[l.sec] = joins(l.sec, items.without(l.name))
		}
	}
	return out
}
