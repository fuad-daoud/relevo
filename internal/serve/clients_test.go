package serve

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// TestAClientListWithAUnixUserStillAuthenticates pins that a stored list whose
// entries name a unix user, which nothing uses, keeps its clients enrolled and
// keeps the name when the list is written again.
func TestAClientListWithAUnixUserStillAuthenticates(t *testing.T) {
	kp, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	id := remote.IDOf(kp.Public)
	row, err := json.Marshal([]map[string]any{{
		"id": id, "label": "alice", "pubkey": keys.MarshalPublic(kp.Public, "alice"),
		"enrolled_at": time.Now(), "unix_user": "alice",
	}})
	if err != nil {
		t.Fatal(err)
	}
	d := testServeDB(t)
	if err := d.KVPut(clientsKVKey, row); err != nil {
		t.Fatal(err)
	}
	c, err := LoadClients(d)
	if err != nil {
		t.Fatalf("LoadClients: %v", err)
	}
	if _, status := c.Lookup(id); status != remote.KeyActive {
		t.Errorf("Lookup = %v, want the key active", status)
	}
	if err := c.Revoke(id, time.Now()); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got, _, err := d.KVGet(clientsKVKey); err != nil || !strings.Contains(string(got), `"unix_user": "alice"`) {
		t.Errorf("stored list = %s, %v; want the unix user kept", got, err)
	}
}
