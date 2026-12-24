package db

// EngineState is what `relevo doctor` reports about the engine this binary
// opens databases with.
type EngineState struct {
	Name string
}

// EngineStatus reports the engine behind the database under root.
func EngineStatus(root string) EngineState {
	return engineStatus(root)
}
