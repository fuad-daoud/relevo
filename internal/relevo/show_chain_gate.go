package relevo

import (
	"os"

	"github.com/fuad-daoud/relevo/internal/text"
)

// showChainCheckGate fills res with the round's chain check log when the
// round has no gate log of its own: a chain runs its checks against its
// writer's newest closed round, so the sealed log is the gate output that
// round holds. The log shown is the one with the highest run number -- runs
// are numbered across the whole chain, so the round's files are listed
// rather than probed run by run. With no check log for the round, res is
// left as it is.
func showChainCheckGate(rt Runtime, sr showRound, res *ShowResult) error {
	names, err := sr.files.list()
	if err != nil {
		return err
	}
	run := text.NewestCheckRun(names, sr.number)
	if run == 0 {
		return nil
	}
	body, missing, err := sr.files.read(rt.Store.CheckLogPath(sr.name, sr.number, run))
	if err != nil || missing {
		return err
	}
	res.Text = text.ChainCheckRunLabel(run) + "\n" + body
	res.Missing = false
	return nil
}

// readFileOrMissing reads path through read, reporting Missing rather than an
// error when it does not exist. read is rt.Store.ReadFile, so a sealed
// round's file is found in the database exactly as a present one is.
func readFileOrMissing(read func(string) ([]byte, error), path string) (text string, missing bool, err error) {
	data, err := read(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", true, nil
		}
		return "", false, err
	}
	return string(data), false, nil
}
