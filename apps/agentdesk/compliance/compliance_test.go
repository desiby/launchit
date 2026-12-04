package compliance

import (
	"testing"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/deals"
	"github.com/launchit/launchit/apps/agentdesk/model"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

var now = time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)

func day(n int) model.Date { return model.Date{Time: time.Date(2026, 12, 4+n, 0, 0, 0, 0, time.UTC)} }

func rules(as []Alert) map[string]string {
	m := map[string]string{}
	for _, a := range as {
		m[a.Rule] = a.Level
	}
	return m
}

func TestMandateRules(t *testing.T) {
	d := store.Data{
		Profile: model.Profile{LicenceNumber: "1", LicenceExpiry: day(30)},
		Players: []model.Player{
			{ID: "a", Name: "A", BirthDate: day(-25 * 365)},
			{ID: "b", Name: "B", BirthDate: day(-16 * 365)},
			{ID: "c", Name: "C", BirthDate: day(-25 * 365)},
		},
		Mandates: []model.Mandate{
			{ID: "1", PlayerID: "a", Start: day(-700), End: day(20), LodgedAt: day(-700)}, // expiring
			{ID: "2", PlayerID: "b", Start: day(-30), End: day(800)},                      // minor, too long, not lodged
			{ID: "3", PlayerID: "c", Start: day(-400), End: day(-1), LodgedAt: day(-400)}, // expired
		},
		Deals: []model.Deal{{ID: "d", PlayerID: "c", Stage: "agreed", Offers: []model.Offer{{ClubID: "x", AnnualWageEUR: 1e6, Years: 2, AgentFeePct: 6, Representing: "player"}}}},
	}
	got := rules(Check(d, deals.DefaultCaps, now))
	want := map[string]string{
		"licence": "warn", "mandate_expiring": "warn", "mandate_term": "critical", "minor_consent": "critical",
		"mandate_lodge": "critical", "mandate_expired": "critical", "no_mandate": "critical", "fee_cap": "warn",
	}
	for r, lvl := range want {
		if got[r] != lvl {
			t.Errorf("rule %s: got %q, want %q (all: %v)", r, got[r], lvl, got)
		}
	}
}

func TestSortedBySeverity(t *testing.T) {
	d := store.Data{Players: []model.Player{{ID: "a", Name: "A"}},
		Mandates: []model.Mandate{{ID: "1", PlayerID: "a", Start: day(-10), End: day(-1)}}}
	as := Check(d, deals.DefaultCaps, now)
	for i := 1; i < len(as); i++ {
		if as[i-1].Level == "info" && as[i].Level != "info" {
			t.Fatalf("not sorted: %+v", as)
		}
	}
}
