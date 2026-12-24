package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

var _ TreeTransport = (*BundleTransport)(nil)

type BundleTransport struct {
	git *git.Client
	tmp string
}

// If tmpDir is "", the state root's tmp directory (<root>/tmp) is used, falling back to os.TempDir().
func NewBundleTransport(g *git.Client, tmpDir string) *BundleTransport {
	if tmpDir == "" {
		if stTmp, err := tmpdir.TempDir(""); err == nil {
			tmpDir = stTmp
		} else {
			tmpDir = os.TempDir()
		}
	}
	return &BundleTransport{git: g, tmp: tmpDir}
}

type fileRemover struct {
	*os.File
	path string
	once sync.Once
}

func (f *fileRemover) Close() error {
	var err error
	f.once.Do(func() {
		err = f.File.Close()
		_ = os.Remove(f.path)
	})
	return err
}

func (t *BundleTransport) Snapshot(ctx context.Context, repo string, refs []string, since string) (Snapshot, error) {
	f, err := os.CreateTemp(t.tmp, "relevo-bundle-*.bundle")
	if err != nil {
		return Snapshot{}, err
	}
	tmpPath := f.Name()
	_ = f.Close()

	heads, empty, err := t.git.BundleCreate(ctx, repo, tmpPath, refs, since)
	if err != nil {
		_ = os.Remove(tmpPath)
		if errors.Is(err, git.ErrRefMissing) && strings.Contains(err.Error(), "since is not an ancestor") {
			return Snapshot{}, fmt.Errorf("%w: %w", ErrSinceUnknown, err)
		}
		return Snapshot{}, err
	}

	if empty {
		_ = os.Remove(tmpPath)
		return Snapshot{
			ContentType: ContentTypeGitBundle,
			Heads:       heads,
			Empty:       true,
		}, nil
	}

	opened, err := openBundleRegular(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return Snapshot{}, err
	}

	return Snapshot{
		ContentType: ContentTypeGitBundle,
		Body:        &fileRemover{File: opened, path: tmpPath},
		Heads:       heads,
		Empty:       false,
	}, nil
}

func (t *BundleTransport) Absorb(ctx context.Context, repo, contentType string, body io.Reader, refs []string) (map[string]string, error) {
	if contentType != ContentTypeGitBundle {
		return nil, ErrUnsupportedType
	}

	tmpFile, err := os.CreateTemp(t.tmp, "relevo-bundle-*.bundle")
	if err != nil {
		return nil, err
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	n, err := io.Copy(tmpFile, body)
	_ = tmpFile.Close()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return map[string]string{}, nil
	}

	heads, err := t.git.BundleHeads(ctx, repo, tmpPath)
	if err != nil {
		return nil, err
	}

	allowed := make(map[string]bool, len(refs))
	for _, r := range refs {
		allowed[r] = true
	}
	for ref := range heads {
		if !allowed[ref] {
			return nil, fmt.Errorf("%w: ref %s", ErrUnexpectedRef, ref)
		}
	}

	return t.git.FetchBundle(ctx, repo, tmpPath, refs)
}

// openBundleRegular re-opens a just-written temp bundle for reading: O_NOFOLLOW
// so a symlink swapped in where the bundle was cannot redirect the read out of
// the temp directory, and a handle Stat so anything that is not a regular file
// (a fifo that would block, a device) is refused. A round runs as this
// same user and can write there, so both checks are needed.
func openBundleRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("bundle %s is not a regular file", path)
	}
	return f, nil
}
