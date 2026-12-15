package config

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
)

// A stored row, an export, a revision snapshot and a peer's entry can each name
// config this build has no use for. Reading skips those names instead of
// refusing the document around them, and no write by name reaches them.

var retiredSections = []Section{"themes"}

var retiredRepoFields = []string{"board_theme"}

// Retired reports whether sec is a section name that reads as absent.
func Retired(sec Section) bool { return slices.Contains(retiredSections, sec) }

// RetiredRepoField reports whether name is a repos entry field that is ignored.
func RetiredRepoField(name string) bool { return slices.Contains(retiredRepoFields, name) }

// RetiredRepoFields lists the ignored fields a repos body carries, each as
// <repository>.<field>, sorted. ParseRepos takes them silently, so a verb that
// sets one by name asks here. A body it cannot read lists none: the parser
// refuses that body itself.
func RetiredRepoFields(body []byte) []string {
	var entries map[string]map[string]json.RawMessage
	if json.Unmarshal(body, &entries) != nil {
		return nil
	}
	var out []string
	for key, fields := range entries {
		for name := range fields {
			if RetiredRepoField(name) {
				out = append(out, key+"."+name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// KeyRetired reports whether a doc key belongs to a retired section, so the
// sync log neither applies a peer's entry for it nor exports its absence as a
// removal.
func (d *SharedDoc) KeyRetired(key string) bool {
	sec, _, _ := strings.Cut(key, keySeparator)
	return Retired(Section(sec))
}
