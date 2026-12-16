package config

// FileApplier is where the harness files a native agent carries land on disk. The
// document declares it because the document decides when to write; the
// implementation knows this machine's harness homes and is bound with WithFiles.
//
// A store with no applier still carries the files and skips only the disk
// write, so the document's pure tests run without a filesystem.
type FileApplier interface {
	// AgentFilePath is the absolute path one native agent's harness file belongs at
	// for one kind; the directory is the kind's harness home from the kind and agent
	// name, so an item cannot steer the write outside it.
	AgentFilePath(kind, agent string) (path string, err error)
	// ReadAgentFile returns what is on disk at path; ok is false when the file
	// is absent or is not a regular file.
	ReadAgentFile(path string) (data []byte, ok bool, err error)
	// WriteAgentFile writes data at path through a temp file and a rename in
	// path's own directory. An agent definition is never executable, whatever mode
	// the item asked for.
	WriteAgentFile(path string, data []byte) (wrote bool, err error)
}

// WithFiles binds the applier the embedded harness files are written through. The
// receiver is unchanged, so a runtime's base store stays unbound.
func (s *Store) WithFiles(files FileApplier) *Store {
	c := *s
	c.files = files
	return &c
}

// AgentRerenderer re-renders one agent's files on every harness kind on PATH. It
// runs once the applying transaction has committed because the render reads the
// config the apply wrote; pre-commit state would write stale files.
//
// It reports nothing: an unrunnable render is a warning, as refreshRoles treats an
// unwritable definition.
type AgentRerenderer func(agent string)

// WithAgentRenders binds the re-render an arriving agents item queues. The receiver
// is unchanged, so a store with no renderer still lands the item and its files.
func (s *Store) WithAgentRenders(rerender AgentRerenderer) *Store {
	c := *s
	c.rerender = rerender
	return &c
}

// captureAfterWrite runs the capture after a write of the agents section has
// committed, so a write adding a native agent also brings the file it names. A
// capture that cannot read the disk leaves the document as the write made it.
func (s *Store) captureAfterWrite(sec Section) {
	if s.files == nil || sec != Agents {
		return
	}
	_, _ = s.CaptureAgentFiles()
}
