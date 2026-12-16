package verb

// Refusal is a failed verb as its caller gets it: mapped class and shown
// message, both from the sync package's own error, whose wording is kept.
func Refusal(code string, err error) *SyncResult {
	return &SyncResult{OK: false, Code: code, Message: err.Error()}
}

// RefusalError turns a result into the error a caller classifies, without
// importing the sync package's sentinels.
func RefusalError(res *SyncResult) error { return VerbError(res) }
