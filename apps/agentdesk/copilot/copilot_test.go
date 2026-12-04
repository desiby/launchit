package copilot

import (
	"testing"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/model"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

func TestMatches(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	dt := func(y int, m time.Month, d int) model.Date { return model.NewDate(y, m, d) }
	data := store.Data{
		Clubs: []model.Club{{ID: "c1", Name: "One", BudgetTier: "low"}, {ID: "c2", Name: "Two", BudgetTier: "high", Needs: []string{"ST"}}},
		Players: []model.Player{
			{ID: "p1", Name: "Cheap CB", Position: "CB", MarketValueEUR: 1_000_000, ContractUntil: dt(2027, 5, 1)},
			{ID: "p2", Name: "Pricey CB", Position: "CB", MarketValueEUR: 20_000_000},
			{ID: "p3", Name: "Striker", Position: "ST", ClubID: "c2"}, // already at the club
		},
		Signals: []model.Signal{
			{ID: "s1", ClubID: "c1", Kind: "injury", Position: "CB", Summary: "CB injured", Date: dt(2026, 12, 2)},
			{ID: "s2", ClubID: "c1", Kind: "need", Position: "GK", Summary: "old", Date: dt(2026, 9, 1)}, // too old
		},
		Contacts: []model.Contact{{ID: "k", ClubID: "c1", Name: "Kim", Role: "SD", Warmth: 4}},
	}
	ms := Matches(data, now)
	if len(ms) != 2 {
		t.Fatalf("want 2 matches, got %+v", ms)
	}
	if ms[0].PlayerID != "p1" || ms[1].PlayerID != "p2" {
		t.Fatalf("ranking wrong: %s then %s", ms[0].Player, ms[1].Player)
	}
	if ms[0].Contact == "" {
		t.Fatal("expected warmest contact on match")
	}
	if TemplatePitch(data, ms[0]) == "" {
		t.Fatal("empty template pitch")
	}
}
