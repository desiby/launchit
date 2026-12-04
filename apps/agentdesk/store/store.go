// Package store keeps agentdesk's data in memory and snapshots it to a JSON
// file after each write. One file on a launchit volume is enough for a single
// agency; a Postgres backend can replace it behind the same methods.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/launchit/launchit/apps/agentdesk/model"
)

var ErrNotFound = errors.New("not found")

// Data is the whole database.
type Data struct {
	Profile  model.Profile   `json:"profile"`
	Players  []model.Player  `json:"players"`
	Clubs    []model.Club    `json:"clubs"`
	Contacts []model.Contact `json:"contacts"`
	Signals  []model.Signal  `json:"signals"`
	Deals    []model.Deal    `json:"deals"`
	Mandates []model.Mandate `json:"mandates"`
}

type Store struct {
	mu   sync.RWMutex
	path string // empty: memory only
	d    Data
}

// Open loads path if it exists. An empty path keeps data in memory only.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.d); err != nil {
		return nil, err
	}
	return s, nil
}

// Empty reports whether the store has no players, clubs or deals.
func (s *Store) Empty() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.d.Players) == 0 && len(s.d.Clubs) == 0 && len(s.d.Deals) == 0
}

// Snapshot returns a deep copy of all data.
func (s *Store) Snapshot() Data {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, _ := json.Marshal(s.d)
	var out Data
	json.Unmarshal(b, &out)
	return out
}

// Update runs fn with exclusive access and persists the result if fn succeeds.
func (s *Store) Update(fn func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := fn(&s.d); err != nil {
		return err
	}
	return s.save()
}

func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(s.d, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// NewID returns a short random id with a prefix, e.g. "pl_3f9a1c2b".
func NewID(prefix string) string {
	b := make([]byte, 5)
	rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// Upsert replaces the item with the same id or appends it. getID reads an id.
func Upsert[T any](list []T, item T, getID func(T) string) []T {
	for i := range list {
		if getID(list[i]) == getID(item) {
			list[i] = item
			return list
		}
	}
	return append(list, item)
}

// Remove deletes the item with id and reports whether it existed.
func Remove[T any](list []T, id string, getID func(T) string) ([]T, bool) {
	for i := range list {
		if getID(list[i]) == id {
			return append(list[:i], list[i+1:]...), true
		}
	}
	return list, false
}

// Find returns a pointer to the item with id, or nil.
func Find[T any](list []T, id string, getID func(T) string) *T {
	for i := range list {
		if getID(list[i]) == id {
			return &list[i]
		}
	}
	return nil
}

// ID accessors for the generic helpers.
func PlayerID(p model.Player) string   { return p.ID }
func ClubID(c model.Club) string       { return c.ID }
func ContactID(c model.Contact) string { return c.ID }
func SignalID(s model.Signal) string   { return s.ID }
func DealID(d model.Deal) string       { return d.ID }
func MandateID(m model.Mandate) string { return m.ID }
func OfferID(o model.Offer) string     { return o.ID }

// ClubName maps club ids to names.
func (d Data) ClubName(id string) string {
	if c := Find(d.Clubs, id, ClubID); c != nil {
		return c.Name
	}
	return ""
}

// PlayerByID returns the player with id, or nil.
func (d Data) PlayerByID(id string) *model.Player { return Find(d.Players, id, PlayerID) }

// SortSignals orders signals newest first.
func SortSignals(s []model.Signal) {
	sort.SliceStable(s, func(i, j int) bool { return s[i].Date.After(s[j].Date.Time) })
}
