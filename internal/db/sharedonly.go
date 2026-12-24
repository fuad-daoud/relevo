package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
)

// ErrSharedOnly refuses to reach the private database through a handle that has none.
var ErrSharedOnly = errors.New("this handle cannot reach the private database")

// SharedOnly is this handle without the private database: Private is nil, and whoever
// holds it can read no secret. It is what code that talks to another machine is given. It
// uses the pool of d, which is the one to close.
func (d *DB) SharedOnly() *DB {
	return &DB{
		sqlDB: d.sqlDB, beginRetry: d.beginRetry, machine: d.machine, path: d.path, lockPath: d.lockPath,
		signer: d.signer, added: d.added, sharedOnly: true,
	}
}

// privateHalf is Private for the functions of this package, whose callers can hold a
// handle that has none: everything asked of it then fails with ErrSharedOnly.
func (d *DB) privateHalf() *DB {
	if p := d.Private(); p != nil {
		return p
	}
	return noPrivate()
}

var noPrivate = sync.OnceValue(func() *DB { return &DB{sqlDB: sql.OpenDB(refuser{})} })

// refuser is a database nobody can connect to.
type refuser struct{}

func (refuser) Connect(context.Context) (driver.Conn, error) { return nil, ErrSharedOnly }

func (refuser) Driver() driver.Driver { return nil }
