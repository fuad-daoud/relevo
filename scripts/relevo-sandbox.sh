#!/bin/sh
# scripts/relevo-sandbox.sh -- a no-root dev sandbox: a directory under
# ~/.local/share/relevo-sandboxes whose HOME, XDG_*, CLAUDE_CONFIG_DIR and
# CODEX_HOME all point inside it, so a sandboxed session resolves every path
# under the sandbox instead of the developer's own home.
#
# Isolation is not built here; it falls out of the exports. Everything a
# process writes goes through one of those variables, so pointing them at
# <root>/<name> is the whole mechanism. This script only wraps it into one
# command and adds the refusals that make it hard to misuse.
#
# What it never does, deliberately: it never touches ~/.local/bin, never runs
# `make install` or `make service`, and never installs harness definitions
# into the caller's home (it copies the already-installed claude, codex and
# opencode definitions into the sandbox instead). The binary lands in
# <root>/<name>/bin, ahead of PATH, so the sandbox's own binary is the one a
# sandboxed shell finds.
#
# Usage:
#   relevo-sandbox.sh create <name> [--no-build] [--old-data <dir>] [--dry-run]
#   relevo-sandbox.sh shell <name>
#   relevo-sandbox.sh pair <a> <b>
#   relevo-sandbox.sh destroy <name> [--force] [--dry-run]
#   relevo-sandbox.sh list [--dry-run]
#   any subcommand with --dry-run: print the actions, write nothing
set -eu

# The root holding every sandbox. RELEVO_SANDBOX_ROOT moves it wholesale, which
# is how the test suite points it at a temp dir and never touches the real one.
default_root="${HOME:-}/.local/share/relevo-sandboxes"

dry_run=0
force=0
no_build=0

die() { printf '%s: %s\n' "$prog" "$*" >&2; exit 1; }
note() { printf '%s\n' "$*"; }
plan() {
	if [ "$dry_run" -eq 1 ]; then printf '%s\n' "$*"; else "$@"; fi
}

# root resolves the sandbox root to an absolute path. It has to be absolute
# before any path check, because every safety check below compares a candidate
# path against this one as a prefix: a relative root would make the comparison
# meaningless.
root() {
	if [ -n "${RELEVO_SANDBOX_ROOT:-}" ]; then
		printf '%s' "$RELEVO_SANDBOX_ROOT"
	else
		printf '%s' "$default_root"
	fi
}

# valid_name enforces ^[a-z][a-z0-9-]{0,12}$: a short lowercase token, so the
# directory under the root cannot carry a slash or a dot-dot, and every path
# built from it is one component long. The range match runs under LC_ALL=C:
# ranges follow the locale's collating order, where a-z can also match
# uppercase (seen on macOS runners), and byte semantics is what the rule
# means. No `local` in POSIX sh, so the temporaries carry a _vn_ prefix
# nothing else in this script uses.
valid_name() {
	if [ -z "${LC_ALL+x}" ]; then
		_vn_unset=1
	else
		_vn_unset=0
		_vn_old=$LC_ALL
	fi
	LC_ALL=C
	case $1 in
	'' | *[!a-z0-9-]* | [0-9]* | -*) _vn_rc=1 ;;
	*) _vn_rc=0 ;;
	esac
	if [ "$_vn_unset" -eq 1 ]; then
		unset LC_ALL
	else
		LC_ALL=$_vn_old
	fi
	[ "$_vn_rc" -eq 0 ] || return 1
	[ "${#1}" -ge 1 ] && [ "${#1}" -le 13 ] || return 1
	return 0
}

# sandbox_dir resolves <root>/<name> and refuses anything that escapes the root.
# The name rule already excludes a slash and a dot-dot, so this is the second
# lock on the same door: the resolved path must still be under the root, and
# must not be the root itself. Every write in this script goes through here.
sandbox_dir() {
	_name=$1
	valid_name "$_name" ||
		die "invalid sandbox name '$_name': use ^[a-z][a-z0-9-]{0,12}\$ (a short lowercase token, no leading digit or dash)"
	_root=$(root)
	case "$_root" in
	/*) ;;
	*) die "the sandbox root '$_root' is not an absolute path; set RELEVO_SANDBOX_ROOT to an absolute path" ;;
	esac
	_dir="$_root/$_name"
	case "$_dir" in
	"$_root"/*) ;;
	*) die "refusing '$_dir': it does not resolve under the sandbox root '$_root'" ;;
	esac
	printf '%s' "$_dir"
}

# repo_root returns the invoking checkout's root, or dies. create builds the
# binary out of the checkout the caller is standing in, so a build from some
# other tree would silently produce a sandbox that is not this branch.
repo_root() {
	_dir=$(pwd)
	if [ -d "$_dir/.git" ] || [ -f "$_dir/.git" ]; then
		_top=$(git -C "$_dir" rev-parse --show-toplevel 2>/dev/null || printf '%s' "$_dir")
		printf '%s' "$_top"
		return 0
	fi
	die "create builds ./cmd/relevo from the invoking checkout, but this directory is not inside a git checkout; run it from a clone of the relevo repo, or pass --no-build"
}

# daemon_running reports whether a foreground daemon holds the sandbox's state
# lock. The lock is a real flock, so the answer needs flock: a shell cannot read
# it otherwise. Without flock the answer is unknown, and destroy treats unknown
# as "not held" only because --force is still there for the operator who knows.
daemon_running() {
	_lock=$1
	[ -e "$_lock" ] || return 1
	if command -v flock >/dev/null 2>&1; then
		flock -n "$_lock" true 2>/dev/null && return 1
		return 0
	fi
	return 1
}

# sb_daemon_stop asks the sandbox's own daemon to exit: the sandbox binary's
# `daemon stop` under the sandbox exports (sb_relevo), so its store default
# root resolves to <sb>/state/relevo and only this sandbox's daemon is
# signalled, via the pid its record in the sandbox's database carries. The
# binary waits bounded for the lock to clear (5s bound, 50ms poll,
# cmd/relevo/startdaemon_unix.go:124-130,181-192) and a SIGTERM it delivers
# itself (:168), so the wait is capped and cannot hang destroy; with no daemon
# it prints `no daemon is running` and exits 0. Exit non-zero only when a
# daemon did not stop (or could not be signalled), which is the timeout case
# cmd_destroy acts on. With no sandbox binary (--no-build) there is no vehicle
# for the stop and nothing the sandbox itself could have started to stop, so
# the stop is skipped with exit 0: create's seed and doctor steps, the paths
# that auto-start a daemon, are skipped with --no-build too (see cmd_create),
# and a foreign daemon holding the sandbox state lock is refused by the
# daemon_running probe in cmd_destroy. No ss/fuser/kill fallback: the pid
# comes from the daemon record, so the binary needs none of
# them, and a from-sh pid lookup without the binary is impossible in POSIX sh.
# Under --dry-run sb_relevo plans the stop instead of running it, so the plan
# names the full exported command.
sb_daemon_stop() {
	[ -x "$_sb/bin/relevo" ] || return 0
	sb_relevo daemon stop
}

# check_old_data refuses a folder that --old-data cannot copy whole. A process that has a
# file in it open may write while it is copied, and a lock would tell that only to one who
# takes it, which can keep the owner's relevo from starting.
check_old_data() {
	[ -f "$1/relevo.db" ] || die "$1 holds no relevo.db, so it is not the state folder of an older relevo"
	[ ! -L "$1/relevo.db" ] && [ ! -L "$1/relevo-local.db" ] || die "a database in $1 is a link, so whether it is in use cannot be seen"
	command -v sqlite3 >/dev/null 2>&1 || die "--old-data needs sqlite3, to take the logins out of the copy"
	if [ -d /proc/self/fd ]; then
		# shellcheck disable=SC2010,SC2012 # what the links point at is read, not their names
		_open=$(ls -l /proc/[0-9]*/fd 2>/dev/null | grep -F -- "-> $1/" | head -n 1) || :
	elif command -v lsof >/dev/null 2>&1; then
		_open=$(lsof +D "$1" 2>/dev/null | head -n 2) || :
	else
		die "whether a relevo runs on $1 cannot be seen here: there is no /proc and no lsof"
	fi
	[ -z "$_open" ] || die "$1 is in use: a process has a file in it open, so stop it or copy the folder first"
}

# copy_old_data copies what a conversion reads: the databases, the installation file and the
# folders of bindings, chains and a server. Everything else stays behind, and with it what
# reaches further than the sandbox: worktrees and links, which belong to real repositories, the
# newer stores, the copy that cloud sync kept, and the logins beside the databases.
copy_old_data() {
	plan mkdir -p "$2"
	for _f in relevo.db relevo.db-wal relevo-local.db relevo-local.db-wal installation.json; do
		if [ -f "$1/$_f" ]; then plan cp -p "$1/$_f" "$2/$_f"; fi
	done
	for _d in "$1"/* "$1/.chains"; do
		[ -d "$_d" ] && [ ! -L "$_d" ] && [ "${_d##*/}" != planners ] || continue
		note "copy $_d"
		[ "$dry_run" -eq 0 ] || continue
		{ tar -C "$1" --exclude=.worktrees -cf - "./${_d##*/}" || : >"$2/.failed"; } | tar -C "$2" -xpf -
		[ ! -e "$2/.failed" ] || die "$_d could not be copied whole"
	done
	plan find "$2" -type l -exec rm -f '{}' +
	check_old_data "$1"
	for _f in relevo.db relevo-local.db; do
		[ -f "$1/$_f" ] || continue
		note "take the secrets, the servers, the accounts, cloud sync, and the earlier versions and imported files that hold them out of $2/$_f"
		[ "$dry_run" -eq 1 ] || clean_old_db "$2/$_f" || die "$2/$_f could not be cleaned; is it the data of v0.27.3?"
	done
}

# clean_old_db takes out of a copied database what opens a server, the cloud or a login. The
# triggers are off because they would note it as an edit that the other machines still have to
# get, which a conversion refuses.
clean_old_db() {
	sqlite3 -batch -bail "$1" >/dev/null <<-'SQL'
		.dbconfig enable_trigger off
		PRAGMA secure_delete = ON;
		BEGIN;
		DELETE FROM secret;
		DELETE FROM config_doc WHERE name IN ('sync', 'servers', 'accounts');
		DELETE FROM config_local WHERE key IN ('sync', 'servers', 'accounts') OR key LIKE 'servers/%' OR key LIKE 'accounts/%';
		DELETE FROM config_revision;
		DELETE FROM config_import;
		COMMIT;
		PRAGMA wal_checkpoint(TRUNCATE);
	SQL
}

copy_logins() {
	# Login, config and definition files, copied when present and never
	# installed: installing would write the caller's own home, while a copy
	# reads it and writes only the sandbox. Session data (projects/,
	# history.jsonl, todos and the rest) is never copied, so transcripts stay
	# in the sandbox and out of the developer home. A copy is of a rotating
	# secret and can be stale; re-login and re-copy when the harness reports
	# an expired session.
	_login=0
	for _f in .credentials.json settings.json settings.shared.json; do
		if [ -f "$HOME/.claude/$_f" ]; then
			plan cp "$HOME/.claude/$_f" "$_sb/claude/$_f"
			_login=1
		fi
	done
	# The agent definitions are what a claude builder resolves its --agent
	# against; without them it fails with `--agent 'plan-executor' not found`.
	if [ -d "$HOME/.claude/agents" ]; then
		plan mkdir -p "$_sb/claude/agents"
		plan cp -r "$HOME/.claude/agents/." "$_sb/claude/agents/"
	else
		note "no $HOME/.claude/agents to copy; install the definitions into the sandbox before using the claude harness"
	fi
	# Hooks are commands settings.json runs on every tool call, and a hook that
	# finds its own files through $HOME now looks inside the sandbox: without
	# a copy it fails, and claude refuses every call the hook guards.
	if [ -d "$HOME/.claude/hooks" ]; then
		plan mkdir -p "$_sb/claude/hooks"
		plan cp -r "$HOME/.claude/hooks/." "$_sb/claude/hooks/"
	fi
	# codex mirrors claude: its login plus its config, never its data.
	if [ -d "${CODEX_HOME:-$HOME/.codex}" ]; then
		for _f in auth.json config.toml; do
			if [ -f "${CODEX_HOME:-$HOME/.codex}/$_f" ]; then
				plan cp "${CODEX_HOME:-$HOME/.codex}/$_f" "$_sb/codex/$_f"
				_login=1
			fi
		done
	fi
	# opencode resolves its agents under $XDG_CONFIG_HOME/opencode/agents, which
	# the sandbox points inside it, so the definitions are copied the same one
	# direction as claude's. service.json and auth.json attach an interactive
	# opencode to the host's service, but relevo runs opencode --standalone,
	# which reads credentials from its own opencode.db; that database holds
	# sessions too, so it is never copied and the login is done inside.
	_oc_cfg="${XDG_CONFIG_HOME:-$HOME/.config}/opencode"
	_oc_state="${XDG_STATE_HOME:-$HOME/.local/state}/opencode"
	_oc_data="${XDG_DATA_HOME:-$HOME/.local/share}/opencode"
	if [ -d "$_oc_cfg/agents" ]; then
		plan mkdir -p "$_sb/config/opencode/agents"
		plan cp -r "$_oc_cfg/agents/." "$_sb/config/opencode/agents/"
	else
		note "no $_oc_cfg/agents to copy; an opencode builder fails with 'Agent not found' until the definitions are in $_sb/config/opencode/agents"
	fi
	if [ -f "$_oc_state/service.json" ] && [ -f "$_oc_data/auth.json" ]; then
		plan mkdir -p "$_sb/state/opencode" "$_sb/data/opencode"
		plan cp "$_oc_state/service.json" "$_sb/state/opencode/service.json"
		plan cp "$_oc_data/auth.json" "$_sb/data/opencode/auth.json"
	else
		note "no running opencode service to attach; copy service.json and auth.json by hand to attach (docs/env-sandbox.md)"
	fi
	# agy resolves ~/.gemini from HOME, so inside the sandbox it reads the
	# sandbox's own: its definitions are copied in, its login is not.
	if [ -d "$HOME/.gemini/config/agents" ]; then
		plan mkdir -p "$_sb/home/.gemini/config/agents"
		plan cp -r "$HOME/.gemini/config/agents/." "$_sb/home/.gemini/config/agents/"
	fi
	note "opencode-backed builders need 'opencode auth login' inside the sandbox: relevo runs opencode standalone, and its credentials live in opencode's own database, which is never copied"
	if [ "$_login" -eq 0 ]; then
		note "no harness login found to copy; log the claude harness in inside the sandbox before using it"
	fi
}

seed_config() {
	# Seed and check run through the sandbox binary under the sandbox
	# exports, addressed by absolute path so no PATH lookup can reach the
	# developer's installed relevo. --no-agents keeps the seed in the
	# sandbox database: definitions arrived above by copy, and installing
	# them would write the caller's home. Both steps tolerate failure: a
	# sandbox without seeded candidates or with a failing doctor is still
	# a working sandbox, and the warning names the manual repair.
	# Seed the sandbox config from the host's, section by section: the host
	# may run another release, whose whole export can hold what this import
	# refuses, so every set section travels by get/set and anything unset is
	# skipped. The host side runs through PATH, the sandbox side
	# through the absolute binary path, so neither lookup can reach the
	# wrong relevo. Secrets never travel this way -- export omits them --
	# so remote placements need `config secret set` inside afterwards, and
	# gates start clean.
	#
	# The database check comes first so a host with no database never runs
	# a get: even a read-only get mints a state tree (database, locks) as a
	# side effect, which would put fresh files outside the sandbox on a
	# machine that never configured relevo. The path rule mirrors
	# store.DefaultRoot.
	#
	# The seed order matters: an actor is cross-checked when it is written,
	# its placement against the servers section and its agent against the
	# agents section, so both must be set before actors or the actors write
	# is refused and the sandbox silently starts without one.
	# relevo.db is where an older host relevo keeps it.
	_hostroot="${XDG_STATE_HOME:-$HOME/.local/state}/relevo"
	_seeded=0
	if [ ! -f "$_hostroot/.stores/shared.db" ] && [ ! -f "$_hostroot/relevo.db" ]; then
		note "no host database in $_hostroot, so no config to copy; the sandbox starts unseeded"
	else
		for _s in candidates policy servers agents actors; do
			if _val=$(relevo config get "$_s" 2>/dev/null); then
				if sb_relevo config set "$_s" "$_val"; then
					_seeded=1
				else
					note "seeding $_s failed; set it by hand inside the sandbox"
				fi
			else
				note "no host $_s to copy; skipping"
			fi
		done
		if [ "$_seeded" -eq 0 ]; then
			sb_relevo config init --no-agents ||
				note "the config seed failed; run 'relevo config init --no-agents' inside the sandbox"
		fi
	fi
	sb_relevo doctor ||
		note "doctor reported failures above; a fresh sandbox starts every harness logged out"
}

cmd_create() {
	_name=$1
	shift
	_old=
	while [ $# -gt 0 ]; do
		case $1 in
		--no-build)
			no_build=1
			shift
			;;
		--old-data)
			[ $# -ge 2 ] || die "--old-data takes the state folder of an older relevo"
			_old=$(cd "$2" 2>/dev/null && pwd -P) || die "$2 is not a folder"
			shift 2
			;;
		*)
			die "create: unknown option $1"
			;;
		esac
	done

	_sb=$(sandbox_dir "$_name")
	# create reads the host config to seed the sandbox, so it must run from a
	# normal shell: inside a sandbox shell XDG_STATE_HOME already points at a
	# sandbox, and the seed would copy the sandbox into itself.
	case "${XDG_STATE_HOME:-}:${XDG_CONFIG_HOME:-}" in
	*relevo-sandboxes/*)
		die "XDG_STATE_HOME or XDG_CONFIG_HOME points inside a sandbox; run create from a normal shell, not a sandbox shell"
		;;
	esac
	if [ "$dry_run" -eq 1 ]; then
		plan test -e "$_sb"
	elif [ -e "$_sb" ]; then
		die "$_sb already exists; destroy it first or pick another name"
	fi

	[ -z "$_old" ] || check_old_data "$_old"

	# The checkout is resolved before anything is written, so a create run from
	# the wrong directory fails without leaving a half-made sandbox behind.
	_src=
	if [ "$no_build" -eq 0 ]; then
		_src=$(repo_root)
		[ -d "$_src/cmd/relevo" ] || die "$_src has no cmd/relevo, so it is not a relevo checkout; pass --no-build to skip the build"
	fi

	note "creating sandbox $_name at $_sb"

	for _d in bin state config data cache claude codex home home/.local; do
		plan mkdir -p "$_sb/$_d"
	done
	# 0700 on every directory: the sandbox holds harness credentials and a
	# database, and nothing under it needs to be readable by another uid.
	if [ "$dry_run" -eq 1 ]; then
		note "chmod 0700 $_sb $_sb/bin $_sb/state $_sb/config $_sb/data $_sb/cache $_sb/claude $_sb/codex $_sb/home $_sb/home/.local"
	else
		for _d in '' bin state config data cache claude codex home home/.local; do
			chmod 0700 "$_sb/$_d"
		done
	fi

	# The sandbox's HOME: harness install paths, git and agy resolve from HOME,
	# not from the exports above, so a daemon that create's own seed steps start
	# would otherwise refresh the developer's installed definitions. Its dot
	# directories are links onto the sandbox's own roots, so a path built as
	# $HOME/.config/opencode and one built as $XDG_CONFIG_HOME/opencode name the
	# same file, as they do outside a sandbox.
	plan ln -s ../config "$_sb/home/.config"
	plan ln -s ../cache "$_sb/home/.cache"
	plan ln -s ../claude "$_sb/home/.claude"
	plan ln -s ../codex "$_sb/home/.codex"
	plan ln -s ../../state "$_sb/home/.local/state"
	plan ln -s ../../data "$_sb/home/.local/share"
	# A builder commits, and git reads its identity from $HOME/.gitconfig.
	if [ -f "$HOME/.gitconfig" ]; then
		plan cp "$HOME/.gitconfig" "$_sb/home/.gitconfig"
	fi

	if [ -n "$_old" ]; then
		# Its rounds name real repositories, so no harness here may do any work.
		note "no harness login and no agent definition is copied beside old data"
		# What is copied is cleaned here, so a copy that was cut off must not stay.
		[ "$dry_run" -eq 1 ] || trap 'rm -rf "$_sb"' EXIT
		trap 'exit 1' HUP INT TERM
		copy_old_data "$_old" "$_sb/state/relevo"
		trap - EXIT HUP INT TERM
	else
		copy_logins
	fi

	if [ "$no_build" -eq 1 ]; then
		note "skipping the build (--no-build): $_sb/bin stays empty, so no config seed and no doctor run"
	else
		plan mkdir -p "$_sb/bin"
		note "go build -o $_sb/bin/relevo ./cmd/relevo   (in $_src)"
		if [ "$dry_run" -eq 0 ]; then
			(cd "$_src" && go build -o "$_sb/bin/relevo" ./cmd/relevo) ||
				die "the build failed; nothing is usable in $_sb yet"
			chmod 0700 "$_sb/bin/relevo"
		fi
		if [ -n "$_old" ]; then
			note "no config seed and no doctor run: the first command in the sandbox converts the old data"
		else
			seed_config
		fi
	fi

	# The marker is what makes this directory a sandbox. destroy refuses any
	# directory without it, so it can never be aimed at an ordinary directory
	# that happens to sit under the root.
	note "printf 'name=$_name\\ncreated=%s\\n' \"\$(date -u +%Y-%m-%dT%H:%M:%SZ)\" > $_sb/sandbox"
	if [ "$dry_run" -eq 0 ]; then
		printf 'name=%s\ncreated=%s\n' "$_name" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$_sb/sandbox"
		chmod 0600 "$_sb/sandbox"
	fi

	write_env_sh "$_name" "$_sb"

	note ""
	note "sandbox $_name is ready. Enter it with:"
	note "  $prog shell $_name"
	[ -n "$_old" ] || note "claude and codex arrive logged in when your home had their logins; opencode does not: log it in inside before using an opencode candidate."
}

# sb_relevo runs the sandbox binary under exactly the exports env.sh writes.
# A step here can start a CLI-spawned daemon that outlives create by minutes,
# and every round it supervises in that time inherits this environment: without
# the sandbox's bin first on PATH, its harnesses and their relevo calls resolve
# the developer's binaries against the sandbox's state. The assignments are
# separate arguments to env, so --dry-run prints the exact environment the real
# run executes under, and a PATH with spaces stays one word.
sb_relevo() {
	# The caller's PATH is expanded here on purpose: env.sh prepends to the
	# PATH of whoever sources it, and this is the same prepend.
	plan env "RELEVO_SANDBOX=$_name" "SB=$_sb" "HOME=$_sb/home" \
		"XDG_STATE_HOME=$_sb/state" "XDG_CONFIG_HOME=$_sb/config" \
		"XDG_DATA_HOME=$_sb/data" "XDG_CACHE_HOME=$_sb/cache" \
		"CLAUDE_CONFIG_DIR=$_sb/claude" "CODEX_HOME=$_sb/codex" \
		"PATH=$_sb/bin:$PATH" "$_sb/bin/relevo" "$@"
}

# write_env_sh writes the export recipe that is the sandbox. Ten exports: nine
# paths, all under the sandbox root, plus the RELEVO_SANDBOX marker, and two
# unsets: the parent session's mastermind ref never enters the sandbox, whose
# database cannot know it, so every sandboxed verb would resolve it to a
# record that is not there.
# XDG_STATE_HOME is what store.DefaultRoot reads, the other three XDG_ roots
# follow the same base, CLAUDE_CONFIG_DIR and CODEX_HOME are the two
# per-process homes, HOME catches every path built from the home directory
# instead, SB is the sandbox path itself for scripts, and PATH puts
# the sandbox's own binary first so a sandboxed shell cannot reach the
# developer's ~/.local/bin/relevo by accident.
#
# RELEVO_SANDBOX carries the sandbox name (valid_name already matched it
# against ^[a-z][a-z0-9-]{0,12}$, so it is safe unquoted) and is what tells a
# process -- and any script handed out to run inside the sandbox -- that it is
# inside one at all. It is set iff the exports above are in force: a shell that
# did not source env.sh has no marker and no sandbox.
write_env_sh() {
	_name=$1
	_sb=$2
	note "write $_sb/env.sh"
	if [ "$dry_run" -eq 0 ]; then
		{
			printf '# %s/env.sh -- sourced by %s shell. Every path a sandboxed process\n' "$_sb" "$prog"
			printf '# resolves lands under the sandbox root, never the developer home.\n'
			printf 'export RELEVO_SANDBOX=%s\n' "$_name"
			printf 'export SB=%s\n' "$_sb"
			printf 'export HOME=%s/home\n' "$_sb"
			printf 'export XDG_STATE_HOME=%s/state\n' "$_sb"
			printf 'export XDG_CONFIG_HOME=%s/config\n' "$_sb"
			printf 'export XDG_DATA_HOME=%s/data\n' "$_sb"
			printf 'export XDG_CACHE_HOME=%s/cache\n' "$_sb"
			printf 'export CLAUDE_CONFIG_DIR=%s/claude\n' "$_sb"
			printf 'export CODEX_HOME=%s/codex\n' "$_sb"
			# The literal $PATH is the point: the sandbox prepends its own bin to
			# the caller's PATH rather than replacing it, so go, git and the
			# harnesses still resolve. It must reach env.sh unexpanded.
			# shellcheck disable=SC2016
			printf 'export PATH=%s/bin:$PATH\n' "$_sb"
			printf 'unset RELEVO_MASTERMIND RELEVO_PLANNER\n'
		} > "$_sb/env.sh"
		chmod 0600 "$_sb/env.sh"
	fi
}

cmd_shell() {
	_name=$1
	shift
	if [ $# -gt 0 ]; then
		die "shell: unknown option $1"
	fi

	_sb=$(sandbox_dir "$_name")
	[ -f "$_sb/sandbox" ] || die "$_sb has no sandbox marker, so it is not a sandbox; create it first"
	[ -f "$_sb/env.sh" ] || die "$_sb has no env.sh, so there is no environment to enter; create it again"

	_shell=${SHELL:-/bin/sh}
	# The whole session inherits the sandbox, not just this command: sourcing
	# here and exec'ing means the login shell, the daemon it starts and every
	# harness child it spawns all resolve under the same root.
	note "entering sandbox $_name in a $_shell"
	set -a
	# shellcheck disable=SC1090,SC1091 # the path is built at run time and written by
	# create, so shellcheck cannot read it
	. "$_sb/env.sh"
	set +a
	exec "$_shell"
}

# in_sandbox runs the sandbox binary of the sandbox $1.
in_sandbox() {
	_name=$1
	_sb=$(sandbox_dir "$_name")
	shift
	sb_relevo "$@"
}

# cmd_pair does what a person does on two machines. The commands start the daemon of each, and
# a daemon stays for as long as its machine is paired.
cmd_pair() {
	[ "$1" != "$2" ] || die "pair needs two different sandboxes"
	for _name in "$1" "$2"; do
		_sb=$(sandbox_dir "$_name")
		[ -f "$_sb/sandbox" ] || die "$_sb has no sandbox marker, so it is not a sandbox; create it first"
		[ -x "$_sb/bin/relevo" ] || die "$_sb has no relevo to run; create it without --no-build"
	done
	# Both are named after this host otherwise, and a machine refuses one of its own name.
	in_sandbox "$1" machine rename "$1"
	in_sandbox "$2" machine rename "$2"
	if [ "$dry_run" -eq 1 ]; then
		in_sandbox "$1" machine invite --address '127.0.0.1:<a free port>' --json
		in_sandbox "$2" machine join '<as the invite says>' --yes
		return 0
	fi
	_try=0
	while :; do
		# Another program can have the port, and then the invite says that nothing listens.
		_invite=$(in_sandbox "$1" machine invite --address "127.0.0.1:$((20000 + ($$ + 977 * _try) % 20000))" --json) || die "$1 cannot invite"
		case $_invite in *'"reachable": true'* | *'"reachable":true'*) break ;; esac
		_try=$((_try + 1))
		[ "$_try" -lt 5 ] || die "the daemon of $1 does not listen; its log is under $(sandbox_dir "$1")/state/relevo"
	done
	# shellcheck disable=SC2046 # the words of the command are its arguments
	in_sandbox "$2" $(printf '%s\n' "$_invite" | sed -n 's/.*"command": *"relevo \(machine join [^"]*\)".*/\1/p') --yes ||
		die "$2 cannot join $1"
	_try=0
	# A machine that still has something to send says so behind the time.
	until in_sandbox "$2" machine list | grep -q "^$1 .*synced .* ago\$" &&
		in_sandbox "$1" machine list | grep -q "^$2 .*synced .* ago\$"; do
		[ "$_try" -lt 240 ] || die "$1 and $2 are paired but do not exchange; relevo machine list in either says why"
		sleep 0.5
		_try=$((_try + 1))
	done
	note "$1 and $2 are paired and have the same data"
}

cmd_destroy() {
	_name=$1
	shift
	while [ $# -gt 0 ]; do
		case $1 in
		--force)
			force=1
			shift
			;;
		*)
			die "destroy: unknown option $1"
			;;
		esac
	done

	_sb=$(sandbox_dir "$_name")

	# The marker is the whole refusal: no marker means this directory was not
	# made by create, so destroying it is destroying something the operator did
	# not ask this script to touch.
	if [ "$dry_run" -eq 1 ]; then
		plan test -f "$_sb/sandbox"
	else
		[ -f "$_sb/sandbox" ] ||
			die "refusing to remove $_sb: it carries no sandbox marker, so this script did not create it"
	fi

	# Stop the sandbox's daemon before removing the directory it writes into:
	# a CLI-spawned daemon outlives the shell that started it, and rm -rf alone
	# would leave it writing into a deleted directory. Q3's ordering: the
	# stop attempt comes first, and a stop that times out is refused without
	# --force and warned past with it. With no sandbox binary, or no daemon,
	# sb_daemon_stop is a no-op that exits 0 and destroy lands exactly on
	# today's path: past the free lock, to the rm -rf.
	if ! sb_daemon_stop; then
		if [ "$force" -eq 0 ]; then
			die "$_sb's daemon did not stop; destroying around a live daemon would leave it writing into a removed directory; pass --force to destroy anyway"
		fi
		note "warning: $_sb's daemon did not stop; continuing with --force"
	fi

	# A held daemon lock means a daemon is still writing into the state root
	# about to be removed: after a successful stop the lock is free, so this
	# fires only when the stop was skipped (no sandbox binary) or ran under
	# --force past a failure. The lock lives at the store default root, one
	# level below the state home: $XDG_STATE_HOME/relevo/.daemon.lock
	# (internal/store/store.go:156-169, daemonlock.go:65; cmd/relevo/daemon.go
	# takes it at store.DefaultRoot), which under the sandbox exports is the
	# path below. --force is the operator saying they know.
	if daemon_running "$_sb/state/relevo/.daemon.lock"; then
		if [ "$force" -eq 0 ]; then
			die "$_sb/state/relevo/.daemon.lock is held, so a daemon is still running in this sandbox; stop it, or pass --force"
		fi
		note "warning: a daemon still holds $_sb/state/relevo/.daemon.lock (--force)"
	fi

	note "destroying sandbox $_name at $_sb"
	# rm -rf on the sandbox directory is the entire rollback: its state, config,
	# data, cache and harness homes all live under it. Go writes its module
	# cache read-only, and with HOME inside the sandbox that cache is too, so
	# rm alone cannot empty those directories.
	plan chmod -R u+w "$_sb"
	plan rm -rf "$_sb"
	if [ "$dry_run" -eq 1 ]; then
		plan test ! -e "$_sb"
	else
		[ -e "$_sb" ] && die "rm -rf left $_sb behind"
		note "sandbox $_name is gone"
		return 0
	fi
}

cmd_list() {
	_root=$(root)
	note "SANDBOX  CREATED  PATH"
	_found=0
	for _d in "$_root"/*; do
		[ -d "$_d" ] || continue
		[ -f "$_d/sandbox" ] || continue
		_found=1
		_created=$(sed -n 's/^created=//p' "$_d/sandbox" 2>/dev/null | head -1)
		[ -n "$_created" ] || _created='-'
		printf '%-7s %-9s %s\n' "$(basename "$_d")" "$_created" "$_d"
	done
	if [ "$_found" -eq 0 ]; then
		note "(no sandboxes under $_root)"
	fi
}

usage() {
	cat <<EOF
usage: $prog {create <name> [--no-build] [--old-data <dir>] | shell <name> | pair <a> <b> | destroy <name> [--force] | list} [--dry-run]

A no-root dev sandbox: a directory under ${RELEVO_SANDBOX_ROOT:-$HOME/.local/share/relevo-sandboxes}
whose HOME, XDG_STATE_HOME, XDG_CONFIG_HOME, XDG_DATA_HOME, XDG_CACHE_HOME,
CLAUDE_CONFIG_DIR and CODEX_HOME all point inside it. The isolation is the
exports; this script wraps them into one command.

  create <name>   make <root>/<name> with bin/ state/ config/ data/ cache/
                  claude/ codex/ home/ env.sh, a sandbox marker, a build of
                  ./cmd/relevo from the invoking checkout, copied claude and
                  codex logins, and a seeded config. Copies
                  ~/.claude/.credentials.json when present.
                  --no-build skips the build (no toolchain needed).
                  --old-data <dir> puts a copy of an older relevo's state
                  folder into the sandbox instead of a config and logins,
                  without its secrets, servers and accounts. The folder is
                  only read, and refused while a process has it open.
  shell <name>    exec \$SHELL with env.sh sourced, so the session, its daemon
                  and its harness children all resolve under the sandbox.
  pair <a> <b>    pair the machines of two sandboxes over loopback, each with
                  its own daemon, and name them after their sandboxes.
  destroy <name>  stop the sandbox's daemon (the sandbox binary's daemon
                  stop, under the sandbox exports), then rm -rf the sandbox
                  directory. Refuses a directory with no marker, and refuses
                  a held daemon lock unless --force.
  list            the sandboxes under the root.

What this script never does: it never touches ~/.local/bin, never runs
'make install' or 'make service', and never runs 'relevo config agents'. The
binary lands in <root>/<name>/bin ahead of PATH, so the sandbox's own binary is
the one a sandboxed shell finds. Installing, and logging the harnesses in
('relevo config agents', then 'relevo doctor' inside the sandbox), are your own
work; agy and opencode start logged out.

--dry-run prints the actions and writes nothing; it may appear anywhere.
Set RELEVO_SANDBOX_ROOT to move the root.
EOF
}

prog=relevo-sandbox.sh
[ "${0##*/}" = "$prog" ] || prog=${0##*/}

# Pull --dry-run out of the argument list before the subcommand reads it, so it
# can appear before or after the subcommand and after its arguments.
for _a in "$@"; do
	shift
	case $_a in
	--dry-run) dry_run=1 ;;
	*) set -- "$@" "$_a" ;;
	esac
done

if [ $# -eq 0 ]; then
	usage >&2
	exit 2
fi

_sub=$1
shift
case $_sub in
create)
	[ $# -ge 1 ] || die "create needs a name"
	cmd_create "$@"
	;;
shell)
	[ $# -ge 1 ] || die "shell needs a name"
	cmd_shell "$@"
	;;
pair)
	[ $# -eq 2 ] || die "pair needs the names of two sandboxes"
	cmd_pair "$@"
	;;
destroy)
	[ $# -ge 1 ] || die "destroy needs a name"
	cmd_destroy "$@"
	;;
list)
	cmd_list
	;;
-h | --help | help)
	usage
	;;
*)
	die "unknown subcommand $_sub"
	;;
esac