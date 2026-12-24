package db

import (
	"sort"
	"sync"
)

// openHandles counts this process's open handles per database file.
var openHandles = struct {
	sync.Mutex
	paths map[string]int
}{paths: map[string]int{}}

// trackHandle counts one more handle on path and returns the name untrackHandle
// takes it back under.
func trackHandle(path string) string {
	key := canonicalPath(path)
	openHandles.Lock()
	defer openHandles.Unlock()
	openHandles.paths[key]++
	return key
}

func untrackHandle(key string) {
	openHandles.Lock()
	defer openHandles.Unlock()
	if openHandles.paths[key]--; openHandles.paths[key] <= 0 {
		delete(openHandles.paths, key)
	}
}

// OpenHandles lists, sorted, every path this process still holds a handle on. A
// test binary checks it once its tests are done: a handle left open holds the
// engine's page cache and file descriptors until the process exits, so leaks add
// up across a package's tests.
func OpenHandles() []string {
	openHandles.Lock()
	defer openHandles.Unlock()
	paths := make([]string, 0, len(openHandles.paths))
	for p := range openHandles.paths {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}
