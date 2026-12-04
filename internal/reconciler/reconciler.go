// Package reconciler implements desired-state reconciliation on the
// control plane. Each pass compares every app's desired state (replicas at
// the current release) with the container rows the agents report on, and
// creates or retires container rows. Agents then converge their local
// Docker engines onto those rows.
package reconciler

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/launchit/launchit/internal/scheduler"
	"github.com/launchit/launchit/internal/store"
)

// NodeTimeout is how long a node may miss heartbeats before it is declared down.
const NodeTimeout = 30 * time.Second

type Reconciler struct {
	Store *store.Store
	Bus   *Bus
	Log   *slog.Logger

	kick     chan struct{}
	mu       sync.Mutex
	unsched  map[string]time.Time // appID -> last unschedulable event
	lastFail map[string]string    // containerID -> last error reported
	finished map[string]int       // appID -> release whose roll-out completed
	primed   bool

	// History retention (zero = defaults).
	LogRetention, MetricRetention time.Duration
}

func New(st *store.Store, bus *Bus, log *slog.Logger) *Reconciler {
	return &Reconciler{Store: st, Bus: bus, Log: log, kick: make(chan struct{}, 1),
		unsched: map[string]time.Time{}, lastFail: map[string]string{}, finished: map[string]int{}}
}

// Kick requests a reconcile pass soon.
func (r *Reconciler) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Run reconciles every interval or when kicked, until ctx is done.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	prune := time.NewTicker(10 * time.Minute)
	defer prune.Stop()
	sample := time.NewTicker(time.Minute)
	defer sample.Stop()
	go r.Store.RecordMetrics(ctx)
	for {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := r.Pass(pctx); err != nil && ctx.Err() == nil {
			r.Log.Warn("reconcile pass failed", "err", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.kick:
			// debounce bursts of kicks
			time.Sleep(150 * time.Millisecond)
		case <-sample.C:
			if err := r.Store.RecordMetrics(ctx); err != nil {
				r.Log.Warn("recording metrics", "err", err)
			}
		case <-prune.C:
			r.Store.PruneEvents(ctx, 14*24*time.Hour)
			lr, mr := r.LogRetention, r.MetricRetention
			if lr == 0 {
				lr = 72 * time.Hour
			}
			if mr == 0 {
				mr = 14 * 24 * time.Hour
			}
			if l, m, err := r.Store.PruneHistory(ctx, lr, mr); err != nil {
				r.Log.Warn("pruning history", "err", err)
			} else if l+m > 0 {
				r.Log.Debug("pruned history", "log_lines", l, "metric_samples", m)
			}
		}
	}
}

// Pass runs one full reconciliation.
func (r *Reconciler) Pass(ctx context.Context) error {
	st := r.Store
	down, err := st.MarkStaleNodesDown(ctx, NodeTimeout)
	if err != nil {
		return err
	}
	for _, n := range down {
		r.Bus.Emit(ctx, "node.left", "", n.Name, fmt.Sprintf("node %s missed heartbeats and was marked down", n.Name), map[string]any{"node_id": n.ID})
	}
	nodes, err := st.ListNodes(ctx)
	if err != nil {
		return err
	}
	status := map[string]string{}
	for _, n := range nodes {
		status[n.ID] = n.Status
	}
	all, err := st.ListContainers(ctx, store.ContainerFilter{})
	if err != nil {
		return err
	}
	var active []store.Container
	byApp := map[string][]store.Container{}
	for _, c := range all {
		if c.DesiredState == "running" {
			active = append(active, c)
			byApp[c.AppID] = append(byApp[c.AppID], c)
		} else if c.DesiredState == "removed" && (c.NodeID == nil || status[*c.NodeID] == "down") && time.Since(c.UpdatedAt) > 5*time.Minute {
			// Its node is gone; nobody will ever confirm removal.
			st.DeleteContainer(ctx, c.ID)
		}
		if c.DesiredState == "running" && (c.ActualState == "failed" || c.ActualState == "exited" || c.ActualState == "dead") && c.Error != "" {
			r.mu.Lock()
			seen := r.lastFail[c.ID] == c.Error
			r.lastFail[c.ID] = c.Error
			r.mu.Unlock()
			if !seen {
				a, _ := st.GetAppByID(ctx, c.AppID)
				pid := ""
				if a != nil {
					pid = a.ProjectID
				}
				r.Bus.Emit(ctx, "container.failed", pid, c.AppName, fmt.Sprintf("container %s of %s failed: %s", c.ID, c.AppName, c.Error), map[string]any{"container_id": c.ID})
			}
		}
	}
	apps, err := st.ListApps(ctx, "")
	if err != nil {
		return err
	}
	vols, err := st.ListVolumes(ctx, "")
	if err != nil {
		return err
	}
	volByKey := map[string]store.Volume{}
	for _, v := range vols {
		volByKey[v.ProjectID+"/"+v.Name] = v
	}
	sched := scheduler.NewState(nodes, active)
	touched := map[string]bool{}

	for i := range apps {
		a := &apps[i]
		if a.Release == 0 {
			continue
		}
		p := PlanApp(a, byApp[a.ID], status)
		r.trackRollout(ctx, a, byApp[a.ID], p)
		for _, id := range p.Remove {
			if err := st.MarkRemoved(ctx, id); err != nil {
				return err
			}
			for _, c := range byApp[a.ID] {
				if c.ID == id && c.NodeID != nil {
					touched[*c.NodeID] = true
					sched.Release(a.ID, *c.NodeID, a.MemoryMB)
				}
			}
		}
		if len(p.CreateSlots) == 0 {
			continue
		}
		// Local volumes pin every replica to the volume's node.
		pinned := ""
		var pinVols []string
		for _, m := range a.Volumes {
			v, ok := volByKey[a.ProjectID+"/"+m.Volume]
			if !ok || v.Driver != "local" {
				continue
			}
			if v.NodeID != nil {
				pinned = *v.NodeID
			} else {
				pinVols = append(pinVols, v.Name)
			}
		}
		for _, slot := range p.CreateSlots {
			n, err := sched.Place(scheduler.Request{AppID: a.ID, MemoryMB: a.MemoryMB, Placement: a.Placement, PinnedNode: pinned})
			if err != nil {
				r.mu.Lock()
				last := r.unsched[a.ID]
				if time.Since(last) > time.Minute {
					r.unsched[a.ID] = time.Now()
					r.mu.Unlock()
					r.Bus.Emit(ctx, "app.unschedulable", a.ProjectID, a.Name, fmt.Sprintf("cannot place %s: %v", a.Name, err), nil)
				} else {
					r.mu.Unlock()
				}
				break
			}
			nodeID := n.ID
			c := &store.Container{AppID: a.ID, Release: a.Release, NodeID: &nodeID, Slot: slot}
			if err := st.InsertContainer(ctx, c); err != nil {
				return err
			}
			for _, vn := range pinVols {
				st.PinVolume(ctx, a.ProjectID, vn, nodeID)
			}
			if len(pinVols) > 0 {
				pinned, pinVols = nodeID, nil
			}
			touched[nodeID] = true
			r.Log.Debug("scheduled container", "app", a.Name, "slot", slot, "node", n.Name, "release", a.Release)
		}
	}
	for id := range touched {
		r.Bus.Hint("node." + id + ".sync")
	}
	r.primed = true
	return nil
}

// trackRollout emits deploy.finished once every replica runs the current
// release and is ready.
func (r *Reconciler) trackRollout(ctx context.Context, a *store.App, cs []store.Container, p Plan) {
	if a.Replicas == 0 || len(p.Remove) > 0 || len(p.CreateSlots) > 0 || len(cs) != a.Replicas {
		return
	}
	for _, c := range cs {
		if c.Release != a.Release || !c.Ready() {
			return
		}
	}
	if r.finished[a.ID] == a.Release {
		return
	}
	r.finished[a.ID] = a.Release
	if r.primed {
		r.Bus.Emit(ctx, "deploy.finished", a.ProjectID, a.Name, fmt.Sprintf("%s v%d is live on %d replica(s)", a.Name, a.Release, a.Replicas), map[string]any{"release": a.Release})
	}
}

// Plan is the outcome of planning one app.
type Plan struct {
	CreateSlots []int
	Remove      []string
}

// PlanApp decides which containers to create and retire for one app.
//
// Rolling strategy (default): surge one new-release container at a time;
// retire an old container only when a new one is ready, so capacity never
// drops below the desired replica count. A new release that never becomes
// ready stalls the roll-out with the old release still serving — the
// operator can then roll back.
//
// Recreate strategy (used for stateful apps): retire all old containers
// first, then start new ones.
func PlanApp(a *store.App, active []store.Container, nodeStatus map[string]string) Plan {
	var p Plan
	var cur, old []store.Container
	for _, c := range active {
		switch {
		case c.NodeID == nil || nodeStatus[*c.NodeID] == "down" || nodeStatus[*c.NodeID] == "":
			p.Remove = append(p.Remove, c.ID) // lost with its node; replace
		case c.Release == a.Release && nodeStatus[*c.NodeID] == "ready":
			cur = append(cur, c)
		default:
			old = append(old, c) // outdated release or draining node
		}
	}
	n := a.Replicas
	if len(cur) > n {
		sort.SliceStable(cur, func(i, j int) bool {
			if cur[i].Ready() != cur[j].Ready() {
				return !cur[i].Ready()
			}
			return cur[i].Slot > cur[j].Slot
		})
		for _, c := range cur[:len(cur)-n] {
			p.Remove = append(p.Remove, c.ID)
		}
		cur = cur[len(cur)-n:]
	}
	ready := 0
	for _, c := range cur {
		if c.Ready() {
			ready++
		}
	}
	missing := n - len(cur)
	if a.Strategy == "recreate" && len(old) > 0 {
		for _, c := range old {
			p.Remove = append(p.Remove, c.ID)
		}
		return p // start replacements next pass, after the old ones are gone
	}
	if missing > 0 && len(old) > 0 {
		allow := 1 - (len(cur) - ready) // max surge of one unready new container
		if allow < 0 {
			allow = 0
		}
		if missing > allow {
			missing = allow
		}
	}
	used := map[int]bool{}
	for _, c := range cur {
		used[c.Slot] = true
	}
	for slot := 1; missing > 0; slot++ {
		if !used[slot] {
			p.CreateSlots = append(p.CreateSlots, slot)
			used[slot] = true
			missing--
		}
	}
	keepOld := n - ready
	if keepOld < 0 {
		keepOld = 0
	}
	if len(old) > keepOld {
		sort.SliceStable(old, func(i, j int) bool {
			if old[i].Ready() != old[j].Ready() {
				return !old[i].Ready()
			}
			return old[i].Release < old[j].Release
		})
		for _, c := range old[:len(old)-keepOld] {
			p.Remove = append(p.Remove, c.ID)
		}
	}
	return p
}
