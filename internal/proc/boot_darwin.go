package proc

import "syscall"

// bootSession is the id macOS gives each boot.
func bootSession() string {
	id, err := syscall.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return ""
	}
	return id
}
