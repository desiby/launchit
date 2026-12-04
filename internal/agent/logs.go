package agent

import (
	"bufio"
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/launchit/launchit/internal/docker"
	"github.com/launchit/launchit/internal/store"
)

// shipper streams container logs to the control plane so they outlive the
// containers (deploys replace containers; Docker's own logs go with them).
type shipper struct {
	a *Agent

	mu      sync.Mutex
	tails   map[string]context.CancelFunc // container id -> follower
	last    map[string]time.Time          // container id -> newest line seen
	buf     []store.LogLine
	dropped int
}

const (
	shipBufferMax = 50000
	shipBatch     = 2000
)

func newShipper(a *Agent) *shipper {
	return &shipper{a: a, tails: map[string]context.CancelFunc{}, last: map[string]time.Time{}}
}

// start loads the resume cursor and runs the flush loop until ctx ends.
func (sh *shipper) start(ctx context.Context) {
	var cur map[string]time.Time
	for i := 0; i < 5; i++ {
		if err := sh.a.call(ctx, "GET", "/v1/agent/logs/cursor?node="+url.QueryEscape(sh.a.cfg.Name), nil, &cur); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	sh.mu.Lock()
	for id, t := range cur {
		sh.last[id] = t
	}
	sh.mu.Unlock()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				sh.flush(context.Background())
				return
			case <-t.C:
				sh.flush(ctx)
			}
		}
	}()
}

// sync starts followers for running containers and stops the rest.
func (sh *shipper) sync(ctx context.Context, running map[string]store.Assignment, dockerIDs map[string]string) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for id, cancel := range sh.tails {
		if _, ok := running[id]; !ok {
			cancel()
			delete(sh.tails, id)
		}
	}
	for id, as := range running {
		if _, ok := sh.tails[id]; ok || dockerIDs[id] == "" {
			continue
		}
		tctx, cancel := context.WithCancel(ctx)
		sh.tails[id] = cancel
		go sh.follow(tctx, as, dockerIDs[id], sh.last[id])
	}
}

func (sh *shipper) follow(ctx context.Context, as store.Assignment, dockerID string, since time.Time) {
	defer func() {
		sh.mu.Lock()
		delete(sh.tails, as.ContainerID)
		sh.mu.Unlock()
	}()
	rc, err := sh.a.dk.ContainerLogs(ctx, dockerID, docker.LogOptions{Follow: true, Timestamps: true, SinceTime: since})
	if err != nil {
		return
	}
	defer rc.Close()
	go func() { <-ctx.Done(); rc.Close() }()
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		raw := sc.Text()
		tsStr, line, ok := strings.Cut(raw, " ")
		ts, err := time.Parse(time.RFC3339Nano, tsStr)
		if !ok || err != nil {
			ts, line = time.Now().UTC(), raw
		}
		// Postgres keeps microseconds; compare at that precision so the
		// resume cursor from the server matches what we sent.
		ts = ts.Truncate(time.Microsecond)
		sh.mu.Lock()
		if !ts.After(sh.last[as.ContainerID]) {
			sh.mu.Unlock()
			continue // already shipped before a restart
		}
		sh.last[as.ContainerID] = ts
		if len(sh.buf) >= shipBufferMax {
			sh.buf = sh.buf[1:]
			sh.dropped++
		}
		sh.buf = append(sh.buf, store.LogLine{At: ts, AppID: as.AppID, ContainerID: as.ContainerID, Slot: as.Slot,
			Release: as.Release, Node: sh.a.cfg.Name, Line: line})
		sh.mu.Unlock()
	}
}

func (sh *shipper) flush(ctx context.Context) {
	for {
		sh.mu.Lock()
		if len(sh.buf) == 0 {
			sh.mu.Unlock()
			return
		}
		n := len(sh.buf)
		if n > shipBatch {
			n = shipBatch
		}
		batch := append([]store.LogLine(nil), sh.buf[:n]...)
		dropped := sh.dropped
		sh.dropped = 0
		sh.mu.Unlock()
		if dropped > 0 {
			sh.a.log.Warn("log buffer overflow; dropped oldest lines", "lines", dropped)
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := sh.a.call(cctx, "POST", "/v1/agent/logs", map[string]any{"node": sh.a.cfg.Name, "lines": batch}, nil)
		cancel()
		if err != nil {
			return // keep the lines; retry on the next tick
		}
		sh.mu.Lock()
		if len(sh.buf) >= n {
			sh.buf = sh.buf[n:]
		}
		sh.mu.Unlock()
	}
}
