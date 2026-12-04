package reconciler

import (
	"testing"

	"github.com/launchit/launchit/internal/store"
)

func ptr(s string) *string { return &s }

func ctr(id string, release, slot int, node, state string) store.Container {
	return store.Container{ID: id, Release: release, Slot: slot, NodeID: ptr(node), ActualState: state, DesiredState: "running"}
}

var nodesOK = map[string]string{"n1": "ready", "n2": "ready", "n3": "down", "n4": "draining"}

func TestScaleUpFromZero(t *testing.T) {
	a := &store.App{Replicas: 3, Release: 1, Strategy: "rolling"}
	p := PlanApp(a, nil, nodesOK)
	if len(p.CreateSlots) != 3 || p.CreateSlots[0] != 1 || p.CreateSlots[2] != 3 {
		t.Fatalf("got %+v", p)
	}
}

func TestScaleDown(t *testing.T) {
	a := &store.App{Replicas: 1, Release: 1, Strategy: "rolling"}
	p := PlanApp(a, []store.Container{ctr("a", 1, 1, "n1", "running"), ctr("b", 1, 2, "n2", "running")}, nodesOK)
	if len(p.Remove) != 1 || p.Remove[0] != "b" || len(p.CreateSlots) != 0 {
		t.Fatalf("got %+v", p)
	}
}

func TestRollingSurgesOneAtATime(t *testing.T) {
	a := &store.App{Replicas: 2, Release: 2, Strategy: "rolling"}
	old := []store.Container{ctr("o1", 1, 1, "n1", "running"), ctr("o2", 1, 2, "n2", "running")}
	p := PlanApp(a, old, nodesOK)
	if len(p.CreateSlots) != 1 || len(p.Remove) != 0 {
		t.Fatalf("step 1: %+v", p)
	}
	// new container exists but is not ready yet: wait
	step2 := append(old, ctr("n1", 2, 1, "n1", "pending"))
	p = PlanApp(a, step2, nodesOK)
	if len(p.CreateSlots) != 0 || len(p.Remove) != 0 {
		t.Fatalf("step 2: %+v", p)
	}
	// new container ready: retire one old, surge the next
	step3 := append(old, ctr("n1", 2, 1, "n1", "running"))
	p = PlanApp(a, step3, nodesOK)
	if len(p.CreateSlots) != 1 || len(p.Remove) != 1 {
		t.Fatalf("step 3: %+v", p)
	}
}

func TestRecreateRemovesOldFirst(t *testing.T) {
	a := &store.App{Replicas: 1, Release: 2, Strategy: "recreate"}
	p := PlanApp(a, []store.Container{ctr("o1", 1, 1, "n1", "running")}, nodesOK)
	if len(p.Remove) != 1 || len(p.CreateSlots) != 0 {
		t.Fatalf("got %+v", p)
	}
}

func TestNodeDownReplaces(t *testing.T) {
	a := &store.App{Replicas: 2, Release: 1, Strategy: "rolling"}
	p := PlanApp(a, []store.Container{ctr("a", 1, 1, "n1", "running"), ctr("b", 1, 2, "n3", "running")}, nodesOK)
	if len(p.Remove) != 1 || p.Remove[0] != "b" || len(p.CreateSlots) != 1 || p.CreateSlots[0] != 2 {
		t.Fatalf("got %+v", p)
	}
}

func TestDrainingIsReplacedBeforeRemoval(t *testing.T) {
	a := &store.App{Replicas: 1, Release: 1, Strategy: "rolling"}
	p := PlanApp(a, []store.Container{ctr("a", 1, 1, "n4", "running")}, nodesOK)
	if len(p.Remove) != 0 || len(p.CreateSlots) != 1 {
		t.Fatalf("got %+v", p)
	}
}
