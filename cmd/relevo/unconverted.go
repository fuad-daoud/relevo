package main

import (
	"errors"

	"github.com/fuad-daoud/relevo/internal/db"
)

// refuseUnconverted stops a command whose state root holds an older relevo's data
// and no stores. Every verb asks here, before it does anything: some write files
// under the root, or take a lock there, long before they open a database, and
// what they would show or store is not what the old data says.
//
// Two kinds of command are let through because their caller acts on the exit
// code: an editor's hook, where a refusal blocks the session, and the status
// line. Each opens the stores first and answers that refusal in its own way.
func refuseUnconverted(args []string) error {
	if answersWithoutData(args) || isHookArgs(args) || isStatuslineArgs(args) {
		return nil
	}
	root := machineRoot()
	if root == "" {
		return nil
	}
	err := db.CheckConverted(db.StoresDir(root))
	if errors.Is(err, db.ErrConvertFirst) {
		return failWrap(codeUnmigrated, err, "%v", err)
	}
	return err
}

// answersWithoutData reports the verbs that describe the program itself, and the one
// that converts the old data.
func answersWithoutData(args []string) bool {
	switch args[0] {
	case "help", "-h", "--help", "version", "-v", "--version", "convert":
		return true
	}
	return false
}
