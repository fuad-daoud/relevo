package db

import (
	"database/sql"
	"time"
)

// rowScanner is the Scan half of *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// collectRows scans every row with scan, then closes the set. A close error is
// reported only when the read itself succeeded.
func collectRows[T any](rows *sql.Rows, scan func(rowScanner) (T, error)) (out []T, err error) {
	defer func() {
		if cerr := rows.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	for rows.Next() {
		v, serr := scan(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// textTime scans a TEXT column that holds a time.
type textTime struct{ to *time.Time }

func (t textTime) Scan(v any) error {
	var s sql.Null[string]
	err := s.Scan(v)
	if err == nil {
		*t.to, err = parseTime(s.V)
	}
	return err
}

// textTimePtr scans a TEXT column that may hold a time.
type textTimePtr struct{ to **time.Time }

func (t textTimePtr) Scan(v any) error {
	if v == nil {
		*t.to = nil
		return nil
	}
	*t.to = new(time.Time)
	return textTime{*t.to}.Scan(v)
}

// orEmpty scans a TEXT column whose NULL means the same as no text.
type orEmpty struct{ to *string }

func (o orEmpty) Scan(v any) error {
	var s sql.Null[string]
	if err := s.Scan(v); err != nil {
		return err
	}
	*o.to = s.V
	return nil
}

// orZero scans an INTEGER column whose NULL means 0.
type orZero[T int | int64] struct{ to *T }

func (o orZero[T]) Scan(v any) error {
	var n sql.Null[int64]
	if err := n.Scan(v); err != nil {
		return err
	}
	*o.to = T(n.V)
	return nil
}

// nullIfEmpty stores an optional TEXT column: an empty string becomes NULL.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func timeOrNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

func scanString(s rowScanner) (string, error) {
	var v string
	if err := s.Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

func scanInt(s rowScanner) (n int, err error) {
	err = s.Scan(&n)
	return n, err
}
