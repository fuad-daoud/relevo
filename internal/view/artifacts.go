package view

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// ArtifactFile is one file in a round's artifact directory.
type ArtifactFile struct {
	// Rel is the path inside NNN-<actor>/, slash-separated, e.g.
	// "summary.md" or "site/index.html".
	Rel   string    `json:"rel"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// RoundArtifacts lists round's artifact files in the directory of actor: those of the
// live binding name, or of the one that left the live list last.
func RoundArtifacts(st *store.Store, name string, round int, actor, output string) ([]ArtifactFile, error) {
	_, err := st.Load(name)
	if errors.Is(err, store.ErrNotFound) {
		removed, found, rerr := st.Removed(name)
		if rerr != nil {
			return nil, rerr
		}
		if !found {
			return nil, fmt.Errorf("binding %q not found (live or archived): %w", name, store.ErrNotFound)
		}
		return SavedArtifacts(st, removed.RecordID, round, actor, output)
	}
	if err != nil {
		return nil, err
	}
	rels, err := artifactRels(st, name, round, actor)
	if err != nil {
		return nil, err
	}
	out := make([]ArtifactFile, 0, len(rels))
	for _, rel := range rels {
		path := filepath.Join(st.ArtifactDir(name, round, actor), filepath.FromSlash(rel))
		size, mtime, ok, serr := st.StatFile(path)
		if !ok {
			if serr == nil {
				serr = fmt.Errorf("%s: not found", rel)
			}
			return nil, serr
		}
		out = append(out, ArtifactFile{Rel: rel, Size: size, MTime: mtime})
	}
	SortArtifacts(out, output)
	return out, nil
}

// SavedArtifacts is RoundArtifacts for the binding with this id, live or not: what was
// saved of it, whoever has its name now.
func SavedArtifacts(st *store.Store, id string, round int, actor, output string) ([]ArtifactFile, error) {
	files, err := st.SavedFiles(id)
	if err != nil {
		return nil, err
	}
	out := make([]ArtifactFile, 0, len(files))
	for _, f := range files {
		if rel, ok := artifactRel(f.Name, round, actor); ok {
			out = append(out, ArtifactFile{Rel: rel, Size: f.Bytes, MTime: f.MTime})
		}
	}
	SortArtifacts(out, output)
	return out, nil
}

// ArtifactName is the round file name of rel in round's artifact directory of actor.
func ArtifactName(round int, actor, rel string) string {
	return fmt.Sprintf("%03d-%s/%s", round, actor, rel)
}

// artifactRel undoes ArtifactName, for a file that is in that directory.
func artifactRel(name string, round int, actor string) (string, bool) {
	rel, ok := strings.CutPrefix(name, ArtifactName(round, actor, ""))
	return rel, ok && rel != ""
}

// artifactRels lists the Rel names of round's artifact files for actor in the live
// binding name.
func artifactRels(st *store.Store, name string, round int, actor string) ([]string, error) {
	names, err := st.RoundFiles(name)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if rel, ok := artifactRel(n, round, actor); ok {
			out = append(out, rel)
		}
	}
	return out, nil
}

// SortArtifacts sorts files with output first, then summary.md, then by Rel:
// output == "" puts summary.md first, because a caller that passes none only
// wants a total.
func SortArtifacts(files []ArtifactFile, output string) {
	rank := func(rel string) int {
		switch {
		case output != "" && rel == output:
			return 0
		case rel == "summary.md":
			return 1
		default:
			return 2
		}
	}
	sort.Slice(files, func(i, j int) bool {
		ri, rj := rank(files[i].Rel), rank(files[j].Rel)
		if ri != rj {
			return ri < rj
		}
		return files[i].Rel < files[j].Rel
	})
}

// ArtifactDirSize returns the total size in bytes of round's artifact files
// for b's actor, live or sealed.
func ArtifactDirSize(st *store.Store, b store.Binding, round int) (int64, error) {
	files, err := RoundArtifacts(st, b.Name, round, b.WriterRole(), "")
	if err != nil {
		return 0, err
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	return total, nil
}

// ArtifactCapExceeded reports whether round's artifact directory is over
// artifactMaxBytes. A size that cannot be read is logged and treated as under
// the cap: a read failure must never block a close.
func ArtifactCapExceeded(st *store.Store, b store.Binding, round int, artifactMaxBytes int64) (bool, int64) {
	total, err := ArtifactDirSize(st, b, round)
	if err != nil {
		slog.Warn("artifact cap: size artifact dir", "binding", b.Name, "round", round, "err", err)
		return false, 0
	}
	return total > artifactMaxBytes, total
}

// ArtifactCapReason is the NEEDS YOU reason for an artifact directory over cap.
func ArtifactCapReason(total, cap int64) string {
	return fmt.Sprintf("artifacts over the cap: %s > %d MB; all of them are saved. Check that the round should write that much, or raise policy.artifact_max_mb",
		FormatMB(total), cap/(1<<20))
}

// FormatMB renders n bytes as megabytes, one decimal place at most with a
// trailing zero removed.
func FormatMB(n int64) string {
	return TrimZeroDecimal(float64(n) / float64(1<<20))
}

// ArtifactLine renders one artifact as the `show --artifacts` line.
func ArtifactLine(f ArtifactFile) string {
	return fmt.Sprintf("%6s  %s  %s", ArtifactSizeText(f.Size), f.MTime.Format("15:04"), f.Rel)
}

// ArtifactSizeText renders n bytes human-readably, one decimal place at most.
func ArtifactSizeText(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1_000_000:
		return TrimZeroDecimal(float64(n)/1_000) + "k"
	default:
		return TrimZeroDecimal(float64(n)/1_000_000) + "M"
	}
}

// TrimZeroDecimal formats v with one decimal place.
func TrimZeroDecimal(v float64) string {
	return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0")
}
