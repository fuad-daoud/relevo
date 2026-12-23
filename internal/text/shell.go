package text

import "strings"

// ShellArg is an argument as it can be pasted into a POSIX shell: bare when a shell passes
// every byte through unchanged, and quoted otherwise. The empty argument is quoted so that
// it still reaches the command.
func ShellArg(a string) string {
	if a != "" && strings.IndexFunc(a, unsafeShellByte) < 0 {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

func unsafeShellByte(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	}
	return !strings.ContainsRune("-._/:@%+=,~", r)
}
