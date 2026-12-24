//go:build !unix

package main

import "errors"

// daemonStarter is the auto-start seam a test replaces.
var daemonStarter = startDaemon

// startDaemon refuses: the daemon holds its place with a file lock, which relevo
// has only on Linux and macOS.
func startDaemon(string) error {
	return errors.New("relevo daemon: auto-start is not supported on this platform")
}

func relevoUnitInstalled() bool { return false }

func daemonPlistInstalled() bool { return false }

// daemonStop refuses: there is no daemon here to stop.
func daemonStop() error {
	return errors.New("relevo daemon: stop is not supported on this platform")
}
