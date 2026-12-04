package reconciler

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/launchit/launchit/internal/pg"
)

const leaderLockKey = 727000

// Elector provides control-plane high availability: any number of API
// servers can run, but only the holder of a session-scoped Postgres
// advisory lock runs the reconciler and scheduler. If the leader dies its
// session ends, the lock is released and another replica takes over within
// one poll interval.
type Elector struct {
	DB       *pg.DB
	Log      *slog.Logger
	Interval time.Duration
	leader   atomic.Bool
}

func (e *Elector) IsLeader() bool { return e.leader.Load() }

// Run blocks until ctx is done, calling lead with a context that is
// cancelled when leadership is lost.
func (e *Elector) Run(ctx context.Context, lead func(context.Context)) {
	if e.Interval == 0 {
		e.Interval = 3 * time.Second
	}
	for ctx.Err() == nil {
		sess, err := e.DB.Session(ctx)
		if err != nil {
			e.Log.Warn("leader election: connect", "err", err)
			sleep(ctx, e.Interval)
			continue
		}
		var got bool
		if err := sess.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, leaderLockKey).Scan(&got); err != nil || !got {
			sess.Close()
			sleep(ctx, e.Interval)
			continue
		}
		e.Log.Info("acquired control-plane leadership")
		e.leader.Store(true)
		lctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { lead(lctx); close(done) }()
		for lctx.Err() == nil {
			sleep(lctx, e.Interval)
			pctx, pc := context.WithTimeout(ctx, 2*time.Second)
			_, err := sess.Exec(pctx, `SELECT 1`)
			pc()
			if err != nil {
				e.Log.Warn("lost control-plane leadership", "err", err)
				break
			}
		}
		e.leader.Store(false)
		cancel()
		<-done
		sess.Close()
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
