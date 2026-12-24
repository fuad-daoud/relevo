package filestore

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"
)

// TestSyncDirFlushesTheFolder uses a folder that opens and that Linux refuses to
// flush, as a flush that works cannot be seen from here.
func TestSyncDirFlushesTheFolder(t *testing.T) {
	var failed *fs.PathError
	if err := syncDir("/proc/self"); !errors.As(err, &failed) || failed.Op != "sync" || !errors.Is(err, syscall.EINVAL) {
		t.Errorf("syncDir = %v, want the refused flush", err)
	}
}
