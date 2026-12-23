package convert

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
)

// unit is a service of systemd that runs a process.
type unit struct {
	name string
	// user is for a service of the user's own manager.
	user bool
}

// systemctl is a variable so a test can answer for the manager: the tests run beside
// real services.
var systemctl = func(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// cgroupOf is a process's control group as the kernel writes it, and a variable for the
// same reason.
var cgroupOf = func(pid int) (string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	return string(raw), err
}

// unitOf is the service whose main process pid is. The process's own control group names
// the service, and the manager confirms it: a daemon that a command or a server started is
// in the group of that one, and stopping it would stop them.
func unitOf(ctx context.Context, pid int) (unit, bool) {
	raw, err := cgroupOf(pid)
	if err != nil {
		return unit{}, false
	}
	u, ok := parseUnit(raw)
	if !ok {
		return unit{}, false
	}
	main, err := systemctl(ctx, u.args("show", "--property=MainPID", "--value", u.name)...)
	return u, err == nil && main == strconv.Itoa(pid)
}

// parseUnit reads the service out of a control group like
// /user.slice/user-1000.slice/user@1000.service/app.slice/relevo.service.
func parseUnit(cgroup string) (unit, bool) {
	for _, line := range strings.Split(cgroup, "\n") {
		group, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		name := path.Base(group)
		return unit{name: name, user: strings.Contains(path.Dir(group), "/user@")},
			strings.HasSuffix(name, ".service") && !strings.HasPrefix(name, "user@")
	}
	return unit{}, false
}

func (u unit) args(args ...string) []string {
	if u.user {
		return append([]string{"--user"}, args...)
	}
	return args
}

// howToEnd is the command that ends a process.
func howToEnd(ctx context.Context, pid int) string {
	if u, ok := unitOf(ctx, pid); ok {
		return "systemctl " + strings.Join(u.args("stop", u.name), " ")
	}
	return fmt.Sprintf("kill %d", pid)
}

func (u unit) stop(ctx context.Context) error {
	_, err := systemctl(ctx, u.args("stop", "--no-ask-password", u.name)...)
	return err
}
