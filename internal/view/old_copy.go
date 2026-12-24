package view

// OldCopy is the sentence for the owner of a machine whose data was put back to an old copy, or
// is one of two copies that both live.
const OldCopy = "This data is an old copy and is not exchanged: `relevo machine renew` makes this a new machine"

// OldCopyLine is the sentence as a line, empty for data that is no old copy.
func OldCopyLine(old bool) string {
	if !old {
		return ""
	}
	return OldCopy + "\n"
}
