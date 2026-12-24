package convert

import (
	"context"
	"strings"
	"testing"
)

func TestParseUnit(t *testing.T) {
	for cgroup, want := range map[string]unit{
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/relevo.service\n":     {name: "relevo.service", user: true},
		"0::/system.slice/relevo-serve.service\n":                                         {name: "relevo-serve.service"},
		"12:cpu:/x\n0::/system.slice/relevo-serve.service":                                {name: "relevo-serve.service"},
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/ghostty-1234.scope\n": {},
		"0::/user.slice/user-1000.slice/session-3.scope\n":                                {},
		"0::/user.slice/user-1000.slice/user@1000.service\n":                              {},
		"":     {},
		"0::/": {},
	} {
		got, ok := parseUnit(cgroup)
		if ok != (want != unit{}) || ok && got != want {
			t.Errorf("%q: %+v, %v", cgroup, got, ok)
		}
	}
}

// manager answers for systemd: it says that main is the main process of every service.
func manager(t *testing.T, main string, err error) *[]string {
	t.Helper()
	var asked []string
	was := systemctl
	t.Cleanup(func() { systemctl = was })
	systemctl = func(_ context.Context, args ...string) (string, error) {
		asked = append(asked, strings.Join(args, " "))
		return main, err
	}
	return &asked
}

func TestStoppingAUnitAsksItsManager(t *testing.T) {
	asked := manager(t, "", nil)
	for _, u := range []unit{{name: "a.service", user: true}, {name: "b.service"}} {
		if err := u.stop(context.Background()); err != nil {
			t.Error(err)
		}
	}
	if got := strings.Join(*asked, "|"); got != "--user stop --no-ask-password a.service|stop --no-ask-password b.service" {
		t.Errorf("asked %q", got)
	}
}
