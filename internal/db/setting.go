package db

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

// configVersionKey is the store_meta row counting the writes of the settings.
const configVersionKey = "config_version"

// Setting is one item of the settings, as every machine may hold it.
type Setting struct {
	Key string
	// Value is the item's JSON. It is ignored in a removed setting.
	Value json.RawMessage
	// Stamp is the last edit a person made, and Machine where it was made. Zero
	// is an item nobody has edited, which any edit wins over.
	Stamp   hlc.Stamp
	Machine string
	// UpdatedAt is when this machine last wrote the value, whoever edited it.
	UpdatedAt time.Time
	// Position orders the items of a section that is a list.
	Position int64
	Removed  bool
}

const settingCols = `key, value, stamp, machine, updated_at, position, removed`

// SettingPut writes one whole row; an empty Machine is this one. It does not move
// ConfigVersion, because one write of a section can be many rows: the writer
// calls ConfigVersionBump once, or a running daemon never reads the change.
func (t *Tx) SettingPut(s Setting) error {
	if s.Stamp > math.MaxInt64 {
		return fmt.Errorf("db: setting %s: stamp %s does not fit its column: %w", s.Key, s.Stamp, ErrInvalid)
	}
	if !s.Removed && s.Value == nil {
		return fmt.Errorf("db: setting %s: no value and not removed: %w", s.Key, ErrInvalid)
	}
	var value any
	if !s.Removed {
		value = string(s.Value)
	}
	if s.Machine == "" {
		s.Machine = t.machine
	}
	if err := t.touchSetting(s.Key); err != nil {
		return err
	}
	if _, err := t.exec(`INSERT OR REPLACE INTO setting (`+settingCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		s.Key, value, int64(s.Stamp), s.Machine, formatTime(s.UpdatedAt), s.Position, s.Removed); err != nil {
		return fmt.Errorf("db: setting put %s: %w", s.Key, mapBusy(err))
	}
	return nil
}

// Setting returns one item, a removed one too; ok is false for one that was never here.
func (t *Tx) Setting(key string) (s Setting, ok bool, err error) {
	row, err := t.setting(key)
	if err != nil || row == nil {
		return Setting{}, false, err
	}
	return *row, true, nil
}

// Settings returns the settings in the order of their sections' lists, then of
// their keys. Removed ones are asked for by the writer that must keep their
// stamps and by whoever sends them on; nobody else has a use for them.
func (d *DB) Settings(includeRemoved bool) ([]Setting, error) {
	return settings(context.Background(), d.sqlDB, includeRemoved)
}

func (t *Tx) Settings(includeRemoved bool) ([]Setting, error) {
	return settings(t.ctx, t.conn, includeRemoved)
}

func (t *ReadTx) Settings(includeRemoved bool) ([]Setting, error) {
	return settings(t.ctx, t.conn, includeRemoved)
}

func settings(ctx context.Context, q queryer, includeRemoved bool) ([]Setting, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+settingCols+`
		FROM setting WHERE ? OR removed = 0 ORDER BY position, key`, includeRemoved)
	if err != nil {
		return nil, fmt.Errorf("db: settings: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanSetting)
	if err != nil {
		return nil, fmt.Errorf("db: settings: %w", mapBusy(err))
	}
	return out, nil
}

func scanSetting(s rowScanner) (Setting, error) {
	var out Setting
	var value *string
	var stamp int64
	var at string
	if err := s.Scan(&out.Key, &value, &stamp, &out.Machine, &at, &out.Position, &out.Removed); err != nil {
		return Setting{}, err
	}
	if value != nil {
		out.Value = json.RawMessage(*value)
	}
	out.Stamp = hlc.Stamp(stamp)
	var err error
	out.UpdatedAt, err = parseTime(at)
	return out, err
}

// ConfigVersion counts the writes of the settings, so that a reader that keeps a
// copy knows when to load again. A store nobody wrote to is at zero.
func (d *DB) ConfigVersion() (int64, error) { return configVersion(d.MetaGet) }

func (t *Tx) ConfigVersion() (int64, error) { return configVersion(t.MetaGet) }

func configVersion(get func(string) (string, bool, error)) (int64, error) {
	text, ok, err := get(configVersionKey)
	if err != nil || !ok {
		return 0, err
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("db: config version %q: %w", text, err)
	}
	return v, nil
}

// ConfigVersionBump records one write of the settings, in its transaction.
func (t *Tx) ConfigVersionBump() error {
	v, err := t.ConfigVersion()
	if err != nil {
		return err
	}
	return t.MetaPut(configVersionKey, strconv.FormatInt(v+1, 10))
}
