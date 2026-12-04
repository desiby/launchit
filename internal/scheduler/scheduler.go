// Package scheduler decides which node a new container should run on.
//
// The policy is deliberately simple and predictable:
//  1. filter: node is ready, matches the app's placement labels, has room
//     for the app's memory reservation, and (for apps with local volumes)
//     is the node the volume lives on;
//  2. score: spread replicas of the same app across nodes first, then
//     prefer the node with the lowest memory utilisation.
package scheduler

import (
	"errors"
	"fmt"
	"sort"

	"github.com/launchit/launchit/internal/store"
)

// ErrNoCapacity means no node satisfied the constraints.
var ErrNoCapacity = errors.New("no node satisfies placement constraints and capacity")

// State is the scheduler's view of the cluster for one planning round.
// Place mutates it so successive placements see earlier decisions.
type State struct {
	Nodes []store.Node
	// perApp[appID][nodeID] = number of active replicas
	perApp map[string]map[string]int
}

// NewState builds scheduling state from nodes and the active containers.
func NewState(nodes []store.Node, active []store.Container) *State {
	s := &State{Nodes: nodes, perApp: map[string]map[string]int{}}
	for _, c := range active {
		if c.NodeID == nil {
			continue
		}
		m := s.perApp[c.AppID]
		if m == nil {
			m = map[string]int{}
			s.perApp[c.AppID] = m
		}
		m[*c.NodeID]++
	}
	return s
}

// Request describes what needs placing.
type Request struct {
	AppID      string
	MemoryMB   int
	Placement  map[string]string
	PinnedNode string // non-empty when a local volume forces a node
}

// Place picks a node, records the reservation and returns the node.
func (s *State) Place(r Request) (*store.Node, error) {
	var cands []int
	var reasons []string
	for i := range s.Nodes {
		n := &s.Nodes[i]
		switch {
		case n.Status != "ready":
			reasons = append(reasons, n.Name+": "+n.Status)
			continue
		case r.PinnedNode != "" && n.ID != r.PinnedNode:
			continue
		case !labelsMatch(n.Labels, r.Placement):
			reasons = append(reasons, n.Name+": labels")
			continue
		case n.MemoryMB > 0 && n.MemoryMB-n.ReservedMemMB < r.MemoryMB:
			reasons = append(reasons, fmt.Sprintf("%s: %dMB free < %dMB", n.Name, n.MemoryMB-n.ReservedMemMB, r.MemoryMB))
			continue
		}
		cands = append(cands, i)
	}
	if len(cands) == 0 {
		if r.PinnedNode != "" {
			return nil, fmt.Errorf("%w (volume pinned to node %s; %v)", ErrNoCapacity, r.PinnedNode, reasons)
		}
		return nil, fmt.Errorf("%w %v", ErrNoCapacity, reasons)
	}
	per := s.perApp[r.AppID]
	sort.SliceStable(cands, func(a, b int) bool {
		na, nb := &s.Nodes[cands[a]], &s.Nodes[cands[b]]
		if per[na.ID] != per[nb.ID] {
			return per[na.ID] < per[nb.ID]
		}
		ua, ub := util(na), util(nb)
		if ua != ub {
			return ua < ub
		}
		return na.Name < nb.Name
	})
	best := &s.Nodes[cands[0]]
	best.ReservedMemMB += r.MemoryMB
	best.Containers++
	if per == nil {
		per = map[string]int{}
		s.perApp[r.AppID] = per
	}
	per[best.ID]++
	return best, nil
}

// Release undoes the bookkeeping for a container being removed.
func (s *State) Release(appID, nodeID string, memMB int) {
	for i := range s.Nodes {
		if s.Nodes[i].ID == nodeID {
			s.Nodes[i].ReservedMemMB -= memMB
			s.Nodes[i].Containers--
		}
	}
	if m := s.perApp[appID]; m != nil && m[nodeID] > 0 {
		m[nodeID]--
	}
}

func util(n *store.Node) float64 {
	if n.MemoryMB <= 0 {
		return float64(n.Containers)
	}
	return float64(n.ReservedMemMB) / float64(n.MemoryMB)
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}
