package harness

import "fmt"

// FileState is the state of one agent's definition file on one harness kind: a
// dry-run InstallOutcome in one word.
type FileState string

const (
	FileUpToDate    FileState = "up to date"
	FileStale       FileState = "stale"
	FileEdited      FileState = "your edit"
	FileEditedNewer FileState = "edit + newer"
	FileMissing     FileState = "missing"
)

// AgentFile is one (agent, harness kind) definition file.
type AgentFile struct {
	Path  string    // absolute path, resolved through the InstallEnv home
	State FileState // the dry-run install's verdict
}

func agentFilesFromResults(env InstallEnv, results []InstallResult) ([]AgentFile, error) {
	var out []AgentFile
	for _, res := range results {
		state, err := fileState(res)
		if err != nil {
			return nil, err
		}
		full, err := env.HomePath(res.Path)
		if err != nil {
			return nil, err
		}
		out = append(out, AgentFile{Path: full, State: state})
	}
	return out, nil
}

func fileState(res InstallResult) (FileState, error) {
	switch res.Outcome {
	case OutcomeWouldWrite:
		return FileMissing, nil
	case OutcomeKeptIdentical:
		return FileUpToDate, nil
	case OutcomeWouldUpdate:
		return FileStale, nil
	case OutcomeKeptDiffers:
		if res.NewerShipped {
			return FileEditedNewer, nil
		}
		return FileEdited, nil
	case OutcomeError:
		return "", fmt.Errorf("%s %s: %s", res.Kind, res.Role, res.Err)
	default:
		return "", fmt.Errorf("%s %s: unexpected install outcome %q", res.Kind, res.Role, res.Outcome)
	}
}
