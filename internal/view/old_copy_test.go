package view

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/store"
)

// TestAnOldCopyIsToldWhateverIsBound pins the sentence on a machine with nothing bound and on
// one where everything is done, which hides the rows and not this.
func TestAnOldCopyIsToldWhateverIsBound(t *testing.T) {
	t.Parallel()
	done := BindingStatus{Name: "webshop", State: string(store.StateDone), Display: "DONE"}
	rep := HideDone(Report{Bindings: []BindingStatus{done}, OldCopy: true})
	for got, want := range map[string]string{
		RenderStatus(Report{OldCopy: true}):                    OldCopy + "\nno bindings\n",
		RenderStatus(rep):                                      OldCopy + "\n1 done · relevo unbind --done to clear\n",
		RenderStatusLine(Report{OldCopy: true}, baseTime, 80):  OldCopy + "\n",
		RenderStatusLine(Report{OldCopy: false}, baseTime, 80): "",
	} {
		if got != want {
			t.Errorf("it says %q, want %q", got, want)
		}
	}
}
