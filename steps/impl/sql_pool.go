package impl

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

// sqlPool keeps the database handles of a sql step, one for each set of
// connection settings. Settings can come from the headers of the message, so
// the number of handles is limited, and a handle that nobody has used for
// sqlIdle is closed. The step's stop hook closes them all when its flow stops;
// the idle timer covers one-shot runs, which have no stop.
type sqlPool struct {
	mu  sync.Mutex
	dbs map[string]*pooledDB
}

type pooledDB struct {
	db      *sql.DB
	refs    int
	idle    *time.Timer
	dropped bool // taken out of the pool by close while in use: the last release closes it
}

// sqlIdle is how long a database handle that is not in use is kept; a variable
// so that tests can shorten it.
var sqlIdle = time.Minute

// maxSQLHandles is the number of different connections a step keeps.
const maxSQLHandles = 32

// get returns the handle for key, opened by open the first time, and a function
// to call when the statement is done.
func (p *sqlPool) get(key string, open func() (*sql.DB, error)) (*sql.DB, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.dbs[key]
	if e == nil {
		if len(p.dbs) >= maxSQLHandles {
			return nil, nil, fmt.Errorf("sql: more than %d different connections in use; the connection options of the step change too much", maxSQLHandles)
		}
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		e = &pooledDB{db: db}
		if p.dbs == nil {
			p.dbs = map[string]*pooledDB{}
		}
		p.dbs[key] = e
	}
	if e.idle != nil {
		e.idle.Stop()
		e.idle = nil
	}
	e.refs++
	return e.db, func() { p.release(key, e) }, nil
}

func (p *sqlPool) release(key string, e *pooledDB) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.refs--; e.refs > 0 {
		return
	}
	if e.dropped {
		// The statement has completed; nobody waits for an error of closing
		// a handle the pool no longer has.
		_ = e.db.Close()
		return
	}
	e.idle = time.AfterFunc(sqlIdle, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if e.refs == 0 && p.dbs[key] == e {
			delete(p.dbs, key)
			e.db.Close()
		}
	})
}

// close closes every handle of the pool and stops its idle timer, returning
// the errors of closing joined. A handle that a statement still uses (only a
// one-shot run, such as a trace, can use the step while its flow stops) is
// not closed under it: close takes it out of the pool, and the release of its
// last statement closes it. The next statement opens a new handle.
func (p *sqlPool) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for key, e := range p.dbs {
		delete(p.dbs, key)
		if e.idle != nil {
			e.idle.Stop() // a timer that already fired finds the handle gone
			e.idle = nil
		}
		if e.refs > 0 {
			e.dropped = true
			continue
		}
		if err := e.db.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sql: close: %w", err))
		}
	}
	return errors.Join(errs...)
}

// size is the number of handles open.
func (p *sqlPool) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.dbs)
}
