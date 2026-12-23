package installation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Rename gives the installation at root another label and keeps its id. The file is
// replaced whole, because an installation without one would take another id.
func Rename(root, label string) (err error) {
	path := filepath.Join(root, FileName)
	if _, _, err := Read(root); err != nil {
		return err
	}
	inst, err := read(path)
	if err != nil {
		return err
	}
	inst.Label = label
	raw, err := json.Marshal(inst)
	if err != nil {
		return fmt.Errorf("installation: encode %s: %w", path, err)
	}
	f, err := os.CreateTemp(root, FileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("installation: write %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name()) // the failure before it is the one to report
		}
	}()
	_, werr := f.Write(raw)
	// On the disk before it takes the place of the file: after a power cut the name must
	// not stand for an empty one.
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("installation: write %s: %w", path, err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("installation: replace %s: %w", path, err)
	}
	return nil
}
