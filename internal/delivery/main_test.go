package delivery

import (
	"net/http"
	"os"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// watchedTransport is the default transport with the transaction lint in front:
// the deliverers push over a client of their own, which uses the default one.
type watchedTransport struct{ *http.Transport }

func (w watchedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	dbtest.TxLint()
	return w.Transport.RoundTrip(r)
}

func TestMain(m *testing.M) {
	http.DefaultTransport = watchedTransport{http.DefaultTransport.(*http.Transport)}
	os.Exit(dbtest.Main(m))
}
