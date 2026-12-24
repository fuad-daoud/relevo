package relevo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/remote"
)

func TestNamesDirFindsAPathAndNotAPartOfOne(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text, dir string
		want      bool
	}{
		{"go test ./cmd/app/...", "/app", false},
		{"go build cmd/root", "/root", false},
		{"see ~/app and ./app", "/app", false},
		{"/application", "/app", false},
		{"/app-old /app.go", "/app", false},
		{"cmd/app then /app", "/app", true},
		{"cd /app && make", "/app", true},
		{"Read /app.", "/app", true},
		{"/app", "/app", true},
		{"file:///home/me/x", "/home/me", true},
		{"make -C/home/me/x", "/home/me", true},
		{"LOG=/home/me/log", "/home/me", true},
		{"\"/home/me\"", "/home/me", true},
		{`C:\Users\me\x\check.bat`, `C:\Users\me`, true},
		{"cat /home/me/pro<j/x", "/home/me/pro<j", true},
	} {
		if got := namesDir(tc.text, tc.dir); got != tc.want {
			t.Errorf("namesDir(%q, %q) = %t, want %t", tc.text, tc.dir, got, tc.want)
		}
	}
}

// The settings are searched as they were written, not as JSON escapes them.
func TestOwnPathsAreFoundInEveryField(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{`C:\Users\me`, "/home/me/pro<j"} {
		for where, edit := range map[string]func(*remote.RoundSettings){
			"check":   func(s *remote.RoundSettings) { s.Check = dir + `/check.bat` },
			"scope":   func(s *remote.RoundSettings) { s.ActorDef.Scope = &pathscope.Scope{Paths: []string{dir}} },
			"pattern": func(s *remote.RoundSettings) { s.Candidates = []candidate.Candidate{{LimitPatterns: []string{dir}}} },
			"login":   func(s *remote.RoundSettings) { s.Logins = map[string][]string{dir: nil} },
			"agent": func(s *remote.RoundSettings) {
				s.Agents = map[string]remote.AgentBundle{"a": {Files: map[string][]byte{"claude": []byte(dir)}}}
			},
		} {
			var s remote.RoundSettings
			edit(&s)
			if err := refuseOwnPaths(s, []string{dir}); err == nil || strings.Contains(err.Error(), dir) {
				t.Errorf("%s in the %s: err = %v, want a refusal that does not repeat it", dir, where, err)
			}
		}
	}
	if err := refuseOwnPaths(remote.RoundSettings{Check: "go test ./cmd/app/..."}, []string{"/app"}); err != nil {
		t.Errorf("a package path refused: %v", err)
	}
}

// repoWithSubdir is a repository outside the home directory, a directory below
// its root, and a link to that directory from elsewhere.
func repoWithSubdir(t *testing.T) (root, sub, link string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(dir, "shop")
	sub, link = filepath.Join(root, "cmd", "api"), filepath.Join(dir, "api")
	for _, d := range []string{filepath.Join(root, ".git"), sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(sub, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	return root, sub, link
}

// A round started below its repository's root knows that directory alone, and the
// root is as much this machine's.
func TestTheRepositoryOfAnOwnDirectoryIsOwnToo(t *testing.T) {
	t.Parallel()
	root, sub, link := repoWithSubdir(t)
	for _, tc := range []struct {
		name, text, from string
		want             bool
	}{
		{"the root from below it", "make -C " + root, sub, true},
		{"a sibling from below the root", root + "/scripts/check.sh", sub, true},
		{"the root from itself", "make -C " + root, root, true},
		{"the root through a link", "make -C " + root, link, true},
		{"the link's target", "make -C " + sub, link, true},
		{"beside the repository", "make -C " + filepath.Dir(root) + "/other", sub, false},
		{"above the repository", "ls " + filepath.Dir(root), sub, false},
		{"above a directory in no repository", "ls " + filepath.Dir(root), filepath.Join(filepath.Dir(root), "plain"), false},
		{"a relative start directory", "make -C " + root, "shop", false},
	} {
		if got := namesOwnDir([]string{tc.text}, []string{tc.from}); got != tc.want {
			t.Errorf("%s: names an own directory = %t, want %t", tc.name, got, tc.want)
		}
	}

	// A linked worktree has a file where the repository has a directory.
	tree := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(tree, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, ".git"), []byte("gitdir: elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !namesOwnDir([]string{"make -C " + tree}, []string{filepath.Join(tree, "cmd")}) {
		t.Error("the root of a linked worktree is not own")
	}
}
