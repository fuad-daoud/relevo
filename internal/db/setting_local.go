package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The machine-local layer of the settings. A row here is a merge-patch over one
// setting, not a value of its own: the shared row stays the whole truth for each
// key and this layer says what this machine overrides, so the fields naming
// things here -- an account's config dir and home, the policy's serve settings
// -- never reach another machine.
//
// The rows sit beside the settings they patch, so that the merged settings and
// their version change in one transaction.

// SettingLocalGet returns the patch stored for key; ok is false when the key has
// no local override.
func (d *DB) SettingLocalGet(key string) ([]byte, bool, error) {
	return settingLocalGet(context.Background(), d.sqlDB, key)
}

func (t *Tx) SettingLocalGet(key string) ([]byte, bool, error) {
	return settingLocalGet(t.ctx, t.conn, key)
}

func settingLocalGet(ctx context.Context, q queryer, key string) ([]byte, bool, error) {
	var patch string
	err := q.QueryRowContext(ctx, `SELECT patch FROM setting_local WHERE key = ?`, key).Scan(&patch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("db: setting local get %s: %w", key, mapBusy(err))
	}
	return []byte(patch), true, nil
}

// SettingLocalKeys returns every local override key starting with prefix, in
// sorted order.
func (d *DB) SettingLocalKeys(prefix string) ([]string, error) {
	return settingLocalKeys(context.Background(), d.sqlDB, prefix)
}

func (t *Tx) SettingLocalKeys(prefix string) ([]string, error) {
	return settingLocalKeys(t.ctx, t.conn, prefix)
}

func settingLocalKeys(ctx context.Context, q queryer, prefix string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT key FROM setting_local ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("db: setting local keys %s: %w", prefix, mapBusy(err))
	}
	keys, err := collectRows(rows, scanString)
	if err != nil {
		return nil, fmt.Errorf("db: setting local keys %s: %w", prefix, err)
	}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
	}
	return out, nil
}

// SettingLocalPut upserts key's patch. It bumps ConfigVersion like any other
// write of the settings: the merged settings the override changes are what a
// running server and the daemon must pick up on their next tick, and that version
// is the one counter both refreshers read. A local write records no revision and
// no stamp, so the bump advertises the change to this machine's readers only.
func (t *Tx) SettingLocalPut(key string, patch []byte, now time.Time) error {
	if _, err := t.exec(`INSERT OR REPLACE INTO setting_local (key, patch, updated_at) VALUES (?, ?, ?)`,
		key, string(patch), formatTime(now)); err != nil {
		return fmt.Errorf("db: setting local put %s: %w", key, mapBusy(err))
	}
	return t.ConfigVersionBump()
}

// SettingLocalDelete removes key's override and bumps ConfigVersion. An
// absent key writes nothing but still bumps: the version is a change counter
// for readers, not a count of stored overrides.
func (t *Tx) SettingLocalDelete(key string) error {
	if _, err := t.exec(`DELETE FROM setting_local WHERE key = ?`, key); err != nil {
		return fmt.Errorf("db: setting local delete %s: %w", key, mapBusy(err))
	}
	return t.ConfigVersionBump()
}
