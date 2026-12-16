package app

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"log"
	"time"
)

// The web server rolls out with a surge: for a moment the old and the new pod
// both serve pages. The control loops (the guard, the car loop and the MQTT
// bridge) still run in only one of them, the leader: the process that holds
// the session advisory lock leaderLock on a connection of its own. A new pod
// serves pages at once and starts the loops when the old one has stopped
// them and let the lock go (at SIGTERM, or with its connection when it dies).
const leaderLock = 0x6c_65_61_64 // "lead"

var (
	// leaderPoll is how often a standby process tries to take the lock.
	leaderPoll = 2 * time.Second
	// leaderCheck is how often the leader checks its lock connection.
	leaderCheck = 5 * time.Second
)

// leaderIdleTimeout ends the lock's session on the server when the leader
// stops talking to it (its node is gone, so nothing closes the connection),
// which frees the lock for another pod. The leader's checks keep it busy.
const leaderIdleTimeout = "30s"

// RunLeader runs loops while this process holds the leader lock, and returns
// once ctx ends, the loops have returned and the lock is released. loops must
// return when its context ends. Without a database (tests) the loops just run.
//
// A leader whose lock connection fails keeps its loops running: the guard
// must not stop for a database outage, and no other process can take the lock
// without the database. It takes the lock again on a new connection, and
// stops its loops only if another process got it first.
func (a *App) RunLeader(ctx context.Context, loops func(context.Context)) {
	if a.DB == nil {
		loops(ctx)
		return
	}
	for {
		conn := a.waitLeader(ctx)
		if conn == nil {
			return // ctx ended
		}
		log.Print("leader: this process runs the guard, car and MQTT loops")
		lctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			loops(lctx)
		}()
		conn, lost := a.holdLeader(ctx, conn)
		stop()
		<-done
		releaseLeader(conn)
		if !lost {
			log.Print("leader: the loops stopped and the lock is released")
			return
		}
		log.Print("leader: another process took the lock; the loops stopped")
	}
}

// waitLeader tries to take the lock every leaderPoll until it gets it, and
// returns the connection that holds it; nil once ctx ends.
func (a *App) waitLeader(ctx context.Context) *sql.Conn {
	logged := false
	for {
		conn, held, err := a.tryLeader(ctx)
		if held {
			return conn
		}
		if err != nil && !logged && ctx.Err() == nil {
			log.Printf("leader: can't take the lock yet: %v", err)
			logged = true
		}
		if !logged && err == nil {
			log.Print("leader: another process runs the control loops; waiting for its lock")
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(leaderPoll):
		}
	}
}

// tryLeader takes the lock on a new connection without waiting. held is
// false with a nil error when another session holds it.
func (a *App) tryLeader(ctx context.Context) (conn *sql.Conn, held bool, err error) {
	conn, err = a.DB.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	// Best effort: a server without idle_session_timeout (before PostgreSQL
	// 14) frees the lock when its TCP keepalive gives up on the connection.
	_, _ = conn.ExecContext(ctx, `SET idle_session_timeout = '`+leaderIdleTimeout+`'`)
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, leaderLock).Scan(&held); err != nil || !held {
		discard(conn)
		return nil, false, err
	}
	return conn, true, nil
}

// holdLeader checks the lock connection every leaderCheck until ctx ends
// (lost false) or another process holds the lock (lost true). It returns the
// connection that holds the lock now, nil if none.
func (a *App) holdLeader(ctx context.Context, conn *sql.Conn) (_ *sql.Conn, lost bool) {
	t := time.NewTicker(leaderCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return conn, false
		case <-t.C:
		}
		if conn != nil {
			pctx, cancel := context.WithTimeout(ctx, leaderCheck)
			err := conn.PingContext(pctx)
			cancel()
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				return conn, false
			}
			log.Printf("leader: the lock connection failed, keeping the loops running: %v", err)
			discard(conn)
			conn = nil
		}
		next, held, err := a.tryLeader(ctx)
		switch {
		case held:
			log.Print("leader: took the lock again")
			conn = next
		case err == nil:
			return nil, true
		}
		// No database: keep the loops running and try again next time.
	}
}

// releaseLeader unlocks and drops the lock connection; closing the session
// would free the lock as well.
func releaseLeader(conn *sql.Conn) {
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, leaderLock)
	discard(conn)
}

// discard closes the connection instead of returning it to the pool, so no
// session state (a lock, the idle timeout) outlives this use.
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}
