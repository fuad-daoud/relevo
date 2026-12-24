package convert

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// Report is what a conversion did, for the owner to read. It names rows by their
// keys and never holds a value: a value can be a secret.
type Report struct {
	// Folder is where the stores are: in use, kept because they differ, or set aside. It is
	// empty where there are none.
	Folder string `json:"folder"`
	// Counts are numbers by what they count.
	Counts map[string]int `json:"counts"`
	// Dropped are old rows and fields that nothing keeps, by the rule that says so.
	Dropped map[string]int `json:"dropped"`
	// Changed are values that were not kept as they were, by the rule.
	Changed map[string]int `json:"changed"`
	// Notes are what the owner may want to look at, one line each.
	Notes []string `json:"notes"`
	// Differences is empty unless the stores do not hold what the old files do.
	Differences []Difference `json:"differences"`
	// Aside are the rounds that are only in stores set aside before.
	Aside []AsideRound `json:"aside"`
}

// NewReport is a report of nothing.
func NewReport() *Report {
	return &Report{Counts: map[string]int{}, Dropped: map[string]int{}, Changed: map[string]int{}, Notes: []string{}, Differences: []Difference{}, Aside: []AsideRound{}}
}

func (r *Report) note(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

const (
	// maxNotes keeps a report readable when one rule applies to very many rows. The
	// counts are whole either way.
	maxNotes       = 200
	maxDifferences = 200
	// maxAside is larger: each is work that is in use nowhere.
	maxAside = 5000
)

// Write prints the report.
func (r *Report) Write(w io.Writer) error {
	var out strings.Builder
	for _, part := range []struct {
		title string
		of    map[string]int
	}{{"Converted", r.Counts}, {"Dropped, because nothing reads it", r.Dropped}, {"Changed on the way", r.Changed}} {
		if len(part.of) == 0 {
			continue
		}
		fmt.Fprintf(&out, "%s:\n", part.title)
		for _, what := range slices.Sorted(maps.Keys(part.of)) {
			fmt.Fprintf(&out, "  %8d  %s\n", part.of[what], what)
		}
	}
	var aside []string
	for _, r := range r.Aside {
		aside = append(aside, r.String())
	}
	lines(&out, "Only in stores that were set aside", aside, maxAside)
	lines(&out, "To look at", r.Notes, maxNotes)
	var found []string
	for _, d := range r.Differences {
		found = append(found, d.String())
	}
	lines(&out, "Differences", found, maxDifferences)
	_, err := io.WriteString(w, out.String())
	return err
}

func lines(out *strings.Builder, title string, all []string, most int) {
	if len(all) == 0 {
		return
	}
	fmt.Fprintf(out, "%s:\n", title)
	for _, line := range all[:min(most, len(all))] {
		fmt.Fprintf(out, "  %s\n", line)
	}
	if rest := len(all) - most; rest > 0 {
		fmt.Fprintf(out, "  and %d more\n", rest)
	}
}
