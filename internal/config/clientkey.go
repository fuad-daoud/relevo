package config

import (
	"github.com/fuad-daoud/relevo/internal/keys"
)

// NormalizeClientKey rewrites a stored client.key carrying the old PEM label,
// so every later read sees the current label. It reports whether it wrote.
// An absent key, or one already carrying the current label, is a no-op
// recording no revision.
func (s *Store) NormalizeClientKey() (bool, error) {
	raw, ok, err := s.db.SecretGet(SecretClientKey)
	if err != nil {
		return false, err
	}
	if !ok || !keys.IsLegacyPrivatePEM(raw) {
		return false, nil
	}
	if err := s.As("daemon", "client key PEM label updated").PutSecret(SecretClientKey, raw); err != nil {
		return false, err
	}
	return true, nil
}
