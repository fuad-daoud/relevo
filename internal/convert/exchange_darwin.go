package convert

import "golang.org/x/sys/unix"

// swap gives two folders each other's name in one step.
func swap(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
