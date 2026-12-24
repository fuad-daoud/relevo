package serve

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/fuad-daoud/relevo/internal/db"
)

// ownerTmpMode is the mode of one owner's temp directory on disk.
const ownerTmpMode = 0o700

// ownerTmpDir is the link one owner writes through: /tmp/rv-<8>, a digest
// of the serve root and the owner id, so two serves on one host never share
// a link and a restart finds the same one. Eight hex is a 32-bit truncation
// of a uniform digest, safe among the handful of owners on one host. The
// literal /tmp keeps the link plus a rounds/ or checks/ leaf short enough to
// leave room for a socket name under the sun_path limit. /tmp is hostile --
// aged and writable by anyone -- so every resolution verifies the link
// with ensureTmpLink before a round or check start can reach it. The bytes live
// in the on-disk target the link points at; the link is only what round and
// check processes see as TMPDIR. The bundle transport keeps its own
// <root>/tmp/<hex>.
func (s *Server) ownerTmpDir(root string) string {
	sum := sha256.Sum256([]byte(s.cfg.Root + "\x00" + filepath.Base(root)))
	return filepath.Join("/tmp", "rv-"+hex.EncodeToString(sum[:])[:8])
}

// ownerTmpTarget is where one owner's tmp bytes live:
// <serve root>/tmp/t/<short>, under the serve root so the disk preflight
// measures the serve filesystem, not /tmp's. The ownerTmpDir link points
// here, so a served round starts while /tmp itself reads full.
func (s *Server) ownerTmpTarget(ownerRoot string) string {
	return filepath.Join(s.cfg.Root, "tmp", "t", shortOwnerDir(filepath.Base(ownerRoot)))
}

// shortOwnerDir is one owner's path component under the serve tmp target:
// the first 8 characters of its 64-hex directory name. The digest is already
// uniform, so truncation stays deterministic in the full owner id; shorter
// test ids pass through untouched. Two owners sharing a prefix would share
// a target, which takes a 32-bit collision among the handful of enrolled
// owners.
func shortOwnerDir(hex string) string {
	if len(hex) > 8 {
		return hex[:8]
	}
	return hex
}

// ensureTmpLink creates or verifies the /tmp link pointing at one owner's
// on-disk tmp target. /tmp is hostile -- aged and writable by anyone --
// so the link is resolved on every call, never cached: a missing link is
// made, an EEXIST falls back to one stat of the race winner's link, and a
// link the caller owns that points elsewhere is removed and remade, since
// only our own link is ours to replace. A non-link, or a link another uid
// owns, is refused untouched and never followed, so a planted path fails the
// owner's round start instead of diverting it. Ownership comes from Lstat,
// which reports the link itself. Every refusal names the path and the fix.
func ensureTmpLink(link, target string, euid uint32) error {
	fi, err := os.Lstat(link)
	if errors.Is(err, fs.ErrNotExist) {
		if serr := os.Symlink(target, link); serr != nil {
			if !errors.Is(serr, fs.ErrExist) {
				return fmt.Errorf("tmp link %s: point it at %s: %w", link, target, serr)
			}
			fi, err = os.Lstat(link)
			if err != nil {
				return err
			}
		} else {
			return nil
		}
	} else if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("tmp link %s is not a symlink: remove it so serve can recreate it pointing at %s", link, target)
	}
	if ouid, _, ok := db.StatOwner(fi); ok && ouid != euid {
		return fmt.Errorf("tmp link %s is owned by uid %d, want %d: remove it or hand it to %d so serve can use it", link, ouid, euid, euid)
	}
	got, err := os.Readlink(link)
	if err != nil {
		return fmt.Errorf("tmp link %s: read it to check it points at %s: %w", link, target, err)
	}
	if got == target {
		return nil
	}
	if err := os.Remove(link); err != nil {
		return fmt.Errorf("tmp link %s: remove it so serve can recreate it pointing at %s: %w", link, target, err)
	}
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("tmp link %s: point it at %s: %w", link, target, err)
	}
	return nil
}
