//go:build unix

package filestore

import "os"

// syncDir makes a new name in a folder outlast a power cut; flushing the file
// alone does not. On macOS Sync also empties the drive's own cache, which a plain
// fsync there leaves alone.
func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }() // it was only flushed, and that answered
	return d.Sync()
}
