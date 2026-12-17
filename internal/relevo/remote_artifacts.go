package relevo

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	relevoview "github.com/fuad-daoud/relevo/internal/view"
)

// downloadTemp writes r into a new temp file beside final and returns its
// path, leaving the rename into place to the apply half. A discarded fetch
// removes it, so the final name never holds a file the apply did not accept.
func downloadTemp(root, final string, r io.ReadCloser) (string, error) {
	defer func() {
		if cerr := r.Close(); cerr != nil {
			slog.Warn("close fetched file failed", "path", final, "err", cerr)
		}
	}()
	dir := filepath.Dir(final)
	if err := housekeep.EnsureRealDir(root, dir); err != nil {
		return "", err
	}
	// The dot keeps a fetch under way out of the round's files.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(final)+".fetch.*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return tmpName, nil
}

// validArtifactRel reports whether a server-sent rel may be written under the
// client's artifact directory: non-empty, relative, and never a ".." element on
// either side of a slash or a backslash. A rel that fails is refused, and nothing is
// written.
func validArtifactRel(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return false
	}
	return !remote.ContainsDotDotRel(rel)
}

// errNotAFileName is why a file is refused whose name could lead out of its round.
var errNotAFileName = errors.New("that is not the name of a round's file")

// firstBadArtifactRel returns the index of the first rel the client refuses,
// or -1 when every rel is acceptable. It answers with an index because the
// empty rel is itself a refusal, so "" cannot mean "none".
func firstBadArtifactRel(files []remote.ArtifactFile) int {
	for i, f := range files {
		if !validArtifactRel(f.Rel) {
			return i
		}
	}
	return -1
}

func artifactListTotal(files []remote.ArtifactFile) int64 {
	var total int64
	for _, f := range files {
		total += f.Size
	}
	return total
}

func hasArtifactRel(files []remote.ArtifactFile, rel string) bool {
	for _, f := range files {
		if f.Rel == rel {
			return true
		}
	}
	return false
}

// fetchedArtifact is one downloaded artifact waiting for the apply half.
type fetchedArtifact struct {
	Name  string // as the round names the file
	Final string
	Temp  string
}

// fetchCatchUpArtifacts downloads a closed reader round's artifact files in
// place of the writer's report and diff. The server strips the relevo block
// from the reader's output at close, so the view's ReportOutcome -- never a
// parse of the body -- is the round's status.
//
// A rel the listing should never carry and a failed download each stop the fetch
// before anything is written. Of a listing over the limit only the output is fetched:
// the rest can be any size and would keep the report waiting, so collectRound brings it
// home afterwards, and the halt is carried for the apply half.
func fetchCatchUpArtifacts(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, cf *catchUpFetch) bool {
	server, name, n := b.Builder.Server, b.Name, view.ClosedRound
	list, err := rt.Remote.RoundArtifacts(ctx, server, name, n)
	if err != nil {
		return cf.fileFailed(b, "the list of files", err)
	}

	if i := firstBadArtifactRel(list.Files); i >= 0 {
		return cf.fileFailed(b, strconv.Quote(list.Files[i].Rel), errNotAFileName)
	}
	if cap := rt.Policy.ArtifactMaxBytes(); artifactListTotal(list.Files) > cap {
		cf.Over = relevoview.ArtifactCapReason(artifactListTotal(list.Files), cap)
		list.Files = slices.DeleteFunc(list.Files, func(f remote.ArtifactFile) bool { return f.Rel != list.Output })
	}
	if !fetchArtifactFiles(ctx, rt, b, view, list, cf) {
		return false
	}
	if !hasArtifactRel(list.Files, list.Output) {
		cf.ReportMissing = true
	}
	return true
}

// fetchArtifactFiles downloads each listed file into a temp beside its final
// path: the output at the path reportPathFor records, every other rel under
// the binding's artifact directory.
func fetchArtifactFiles(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, list remote.ArtifactList, cf *catchUpFetch) bool {
	server, name, n := b.Builder.Server, b.Name, view.ClosedRound
	dir := rt.Store.ArtifactDir(name, n, b.WriterRole())
	for _, f := range list.Files {
		file := relevoview.ArtifactName(n, b.WriterRole(), f.Rel)
		final := filepath.Join(dir, filepath.FromSlash(f.Rel))
		if f.Rel == list.Output {
			final = reportPathFor(rt, b)
		}
		var temp string
		rc, err := rt.Remote.RoundArtifact(ctx, server, name, n, f.Rel)
		if err == nil {
			temp, err = downloadTemp(rt.Store.Dir(name), final, rc)
		}
		if err != nil {
			return cf.fileFailed(b, file, err)
		}
		cf.Artifacts = append(cf.Artifacts, fetchedArtifact{Name: file, Final: final, Temp: temp})
		if f.Rel == list.Output {
			cf.ReportTemp = temp
		}
	}
	return true
}

// applyCatchUpArtifacts renames a reader's downloaded artifact temps into
// place. Every temp was written beside its final path, so the rename is the
// same atomic install the writer's report rename is.
func applyCatchUpArtifacts(b store.Binding, round int, cf *catchUpFetch) error {
	for _, a := range cf.Artifacts {
		if err := os.Rename(a.Temp, a.Final); err != nil {
			return bringHomeErr(b, round, a.Name, err)
		}
	}
	return nil
}
