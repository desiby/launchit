package scheduler

import (
	"errors"
	"testing"

	"github.com/launchit/launchit/internal/store"
)

func nodes() []store.Node {
	return []store.Node{
		{ID: "a", Name: "a", Status: "ready", MemoryMB: 1000, Labels: map[string]string{"zone": "x"}},
		{ID: "b", Name: "b", Status: "ready", MemoryMB: 1000, Labels: map[string]string{"zone": "y", "gpu": "true"}},
		{ID: "c", Name: "c", Status: "down", MemoryMB: 4000},
	}
}

func TestSpread(t *testing.T) {
	s := NewState(nodes(), nil)
	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		n, err := s.Place(Request{AppID: "app", MemoryMB: 100})
		if err != nil {
			t.Fatal(err)
		}
		seen[n.ID]++
	}
	if seen["a"] != 2 || seen["b"] != 2 || seen["c"] != 0 {
		t.Fatalf("expected even spread over ready nodes, got %v", seen)
	}
}

func TestPlacementLabelsAndPin(t *testing.T) {
	s := NewState(nodes(), nil)
	n, err := s.Place(Request{AppID: "gpu", MemoryMB: 100, Placement: map[string]string{"gpu": "true"}})
	if err != nil || n.ID != "b" {
		t.Fatalf("label placement: %v %v", n, err)
	}
	n, err = s.Place(Request{AppID: "db", MemoryMB: 100, PinnedNode: "a"})
	if err != nil || n.ID != "a" {
		t.Fatalf("pinned placement: %v %v", n, err)
	}
}

func TestCapacity(t *testing.T) {
	s := NewState(nodes(), nil)
	for i := 0; i < 2; i++ {
		if _, err := s.Place(Request{AppID: "big", MemoryMB: 900}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Place(Request{AppID: "big", MemoryMB: 900}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("expected ErrNoCapacity, got %v", err)
	}
}
