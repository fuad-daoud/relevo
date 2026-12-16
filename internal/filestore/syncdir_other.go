//go:build !unix

package filestore

// syncDir does nothing: Windows refuses to flush a folder that os.Open opened. A
// power cut there can lose the name of a file that was just saved.
func syncDir(string) error { return nil }
