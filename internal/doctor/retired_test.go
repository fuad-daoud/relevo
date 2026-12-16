package doctor

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// TestRetiredHooksRow pins when doctor speaks about the stored hooks section and
// policy.notify, and that it does so in one row: a warning only while something
// the owner can take out is stored, and nothing when neither holds anything.
func TestRetiredHooksRow(t *testing.T) {
	t.Parallel()

	const (
		hooks  = `{"events":{"state_changed":[["hooks/state_changed.d/a.sh"]]}}`
		notify = `{"max_switches":1,"notify":{"webhooks":[{"url":"https://example.com/x"}]}}`
	)
	for _, tc := range []struct {
		name                 string
		hooks, local, policy string
		want                 bool
		severity             Severity
		detail, fix          string
	}{
		{name: "neither stored"},
		{name: "both stored empty", hooks: `{"events":{}}`, policy: `{"notify":{"webhooks":[]}}`},
		{name: "both", hooks: hooks, policy: notify, want: true, severity: SevWarn, detail: "hooks, policy.notify", fix: "relevo config unset policy.notify"},
		{name: "notify alone", policy: notify, want: true, severity: SevWarn, detail: ": policy.notify;", fix: "relevo config unset policy.notify"},
		{name: "section alone", hooks: hooks, want: true, severity: SevOK, detail: ": hooks;"},
		{name: "only a row this machine kept to itself", hooks: `{}`, local: `{"local":{"state_changed":[["/opt/ring.sh"]]}}`, want: true, severity: SevOK, detail: ": hooks;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })
			if err := d.Tx(func(tx *db.Tx) error {
				for name, body := range map[string]string{"hooks": tc.hooks, "policy": tc.policy} {
					if body == "" {
						continue
					}
					if err := tx.SettingPut(db.Setting{Key: name, Value: []byte(body)}); err != nil {
						return err
					}
				}
				if tc.local == "" {
					return nil
				}
				return tx.SettingLocalPut("hooks", []byte(tc.local), time.Now())
			}); err != nil {
				t.Fatalf("store the rows: %v", err)
			}

			c, ok := retiredHooksCheck(config.Open(d))
			if ok != tc.want {
				t.Fatalf("row = %+v, %v; want present %v", c, ok, tc.want)
			}
			if !ok {
				return
			}
			if c.Severity != tc.severity || c.Fix != tc.fix || !strings.Contains(c.Detail, tc.detail) {
				t.Errorf("row = %+v, want severity %v, fix %q and a detail holding %q", c, tc.severity, tc.fix, tc.detail)
			}
		})
	}
}
