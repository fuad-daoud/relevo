//go:build !linux

package convert

// readFacts knows nothing here: only Linux tells what another process was started with.
func readFacts(int) (facts, bool) { return facts{}, false }

func processIDs() []int { return nil }
