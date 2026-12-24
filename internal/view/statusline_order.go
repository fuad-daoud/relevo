package view

// This file holds the statusline's finished-last ordering: the one projection
// both the text statusline and the JSON document read ranks running entries
// ahead of finished ones, so a finished chain never pushes a running one past
// the host's visible rows. It lives apart from statusline.go because that file
// is at the project's size cap.

// statusLineFinished reports whether a status row is finished: its Display is
// DONE. DONE bindings never reach the statusline, so finished rows are exactly
// done-chain rows.
func statusLineFinished(b BindingStatus) bool {
	return b.Display == "DONE"
}

// orderStatusLineBindings ranks finished rows last, stably. The others keep
// their incoming order, which ApplyChains already attention-sorts; finished
// rows keep theirs.
func orderStatusLineBindings(bindings []BindingStatus) []BindingStatus {
	out := make([]BindingStatus, 0, len(bindings))
	var finished []BindingStatus
	for _, b := range bindings {
		if statusLineFinished(b) {
			finished = append(finished, b)
		} else {
			out = append(out, b)
		}
	}
	return append(out, finished...)
}
