//go:build !unix

package store

import "errors"

// HandOff refuses: an image here cannot be replaced in place.
func (l *DaemonLock) HandOff(func(fd int) error) error { return errors.ErrUnsupported }

// AdoptDaemonLock finds nothing: no image hands its lock over here.
func (s *Store) AdoptDaemonLock(int) (*DaemonLock, bool) { return nil, false }
