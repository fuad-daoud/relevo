package config

import (
	"context"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// TestReadersWaitForNoWriter pins that every read of the stored configuration
// answers while another process holds the turn to write: a statusline reads it
// many times a minute.
func TestReadersWaitForNoWriter(t *testing.T) {
	s := openStoreWith(t, db.Options{BeginRetry: 50 * time.Millisecond})
	seedSections(t, s, map[Section]string{Policy: `{}`})
	release, err := flock.Acquire(context.Background(), s.db.Path()+".lock", time.Second)
	if err != nil {
		t.Fatalf("hold the write turn: %v", err)
	}
	t.Cleanup(release)

	for name, read := range map[string]func() error{
		"Body": func() error { _, _, err := s.Body(Policy); return err },
		"Has":  func() error { _, err := s.Has(Hooks); return err },
		"Load": func() error { _, err := s.Load(); return err },
		"HookDoc": func() error {
			_, err := s.HookDoc()
			return err
		},
		"storedAgentItems": func() error { _, err := s.storedAgentItems(); return err },
	} {
		if err := read(); err != nil {
			t.Errorf("%s while another process writes = %v, want an answer", name, err)
		}
	}
}
