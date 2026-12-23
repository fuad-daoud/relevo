package view

import (
	"fmt"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/sanitize"
	"github.com/fuad-daoud/relevo/internal/text"
)

// SettingConflict is a setting that two machines edited without knowing of each other. The
// newer edit is in force on both.
type SettingConflict struct {
	Setting string      `json:"setting"`
	Kept    SettingEdit `json:"kept"`
	Lost    SettingEdit `json:"lost"`
	Rev     int64       `json:"rev"`
	// Restore is the command that puts the edit that lost in force, as a new edit.
	Restore string `json:"restore"`
}

// SettingEdit is the machine an edit was made on, and when.
type SettingEdit struct {
	Machine string    `json:"machine"`
	At      time.Time `json:"at"`
}

// SettingConflictsOf is what the owner is told of the conflicts. The names in them were
// chosen on other machines, so nothing here passes one on as it came.
func SettingConflictsOf(conflicts []config.Conflict) []SettingConflict {
	var out []SettingConflict
	edit := func(e config.Edit) SettingEdit {
		return SettingEdit{Machine: oneLine(e.Machine), At: e.At}
	}
	for _, c := range conflicts {
		key := oneLine(c.Key)
		out = append(out, SettingConflict{
			Setting: key, Kept: edit(c.Kept), Lost: edit(c.Lost), Rev: c.Rev,
			Restore: fmt.Sprintf("relevo config restore %s --rev %d", text.ShellArg(key), c.Rev),
		})
	}
	return out
}

// oneLine keeps text from ending its line, which would let it forge the next one.
func oneLine(s string) string {
	return strings.ReplaceAll(sanitize.Text(s), "\n", "�")
}

// RenderSettingConflicts is the list of them, three lines each, and nothing for none.
func RenderSettingConflicts(conflicts []SettingConflict) string {
	if len(conflicts) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("setting conflicts\n")
	at := func(e SettingEdit) string {
		return e.Machine + " at " + e.At.Local().Format("2006-01-02 15:04")
	}
	for _, c := range conflicts {
		fmt.Fprintf(&sb, "  %s\n    kept the edit of %s, not that of %s\n    for the other: %s\n",
			c.Setting, at(c.Kept), at(c.Lost), c.Restore)
	}
	return sb.String()
}

// settingConflictsLine is the one line for a statusline, empty for none.
func settingConflictsLine(n int) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "1 setting conflict\n"
	default:
		return fmt.Sprintf("%d setting conflicts\n", n)
	}
}
