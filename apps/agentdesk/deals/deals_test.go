package deals

import (
	"strings"
	"testing"

	"github.com/launchit/launchit/apps/agentdesk/model"
)

func hasFlag(fs []Flag, sub string) bool {
	for _, f := range fs {
		if strings.Contains(f.Text, sub) {
			return true
		}
	}
	return false
}

func TestCommission(t *testing.T) {
	o := model.Offer{AnnualWageEUR: 500_000, Years: 4, SigningBonusEUR: 100_000, AgentFeePct: 3, Representing: "player"}
	if got, want := Commission(o), int64(63_000); got != want { // 3% of 2.1m
		t.Fatalf("commission = %d, want %d", got, want)
	}
	o.Representing, o.TransferFeeEUR, o.AgentFeePct = "releasing_club", 4_000_000, 10
	if got := Commission(o); got != 400_000 {
		t.Fatalf("releasing club commission = %d", got)
	}
}

func TestCapPct(t *testing.T) {
	c := DefaultCaps
	cases := []struct {
		rep  string
		wage int64
		want float64
	}{
		{"player", 100_000, 5}, {"player", 500_000, 3}, {"dual", 100_000, 10}, {"dual", 500_000, 6},
		{"engaging_club", 500_000, 3}, {"releasing_club", 500_000, 10},
	}
	for _, tc := range cases {
		if got := c.CapPct(model.Offer{Representing: tc.rep, AnnualWageEUR: tc.wage}); got != tc.want {
			t.Errorf("%s %d: cap %v, want %v", tc.rep, tc.wage, got, tc.want)
		}
	}
}

func TestFlags(t *testing.T) {
	p := &model.Player{AnnualWageEUR: 600_000, MarketValueEUR: 1_000_000}
	o := model.Offer{AnnualWageEUR: 300_000, Years: 1.5, AgentFeePct: 8, Representing: "player",
		Clauses: []string{"Club option to extend by 2 years"}}
	fs := Flags(p, o, DefaultCaps)
	for _, want := range []string{"above the 3.0% FFAR cap", "Short contract", "below the player's current wage", "one-sided option"} {
		if !hasFlag(fs, want) {
			t.Errorf("missing flag %q in %+v", want, fs)
		}
	}
	for _, f := range fs {
		if strings.Contains(f.Text, "FFAR cap") && f.Level != "warn" {
			t.Errorf("advisory caps should warn, got %s", f.Level)
		}
	}
	caps := DefaultCaps
	caps.Enforced = true
	for _, f := range Flags(p, o, caps) {
		if strings.Contains(f.Text, "FFAR cap") && f.Level != "critical" {
			t.Errorf("enforced caps should be critical, got %s", f.Level)
		}
	}
}

func TestCompareMarksBest(t *testing.T) {
	d := model.Deal{Offers: []model.Offer{
		{ID: "a", TransferFeeEUR: 3_000_000, AnnualWageEUR: 500_000, Years: 4, AgentFeePct: 3},
		{ID: "b", TransferFeeEUR: 4_000_000, AnnualWageEUR: 400_000, Years: 3, AgentFeePct: 3},
	}}
	an := Compare(nil, d, DefaultCaps)
	if !contains(an[0].Best, "guaranteed") || !contains(an[1].Best, "fee") {
		t.Fatalf("best markers wrong: %+v / %+v", an[0].Best, an[1].Best)
	}
	if an[0].GuaranteedEUR != 2_000_000 {
		t.Fatalf("guaranteed = %d", an[0].GuaranteedEUR)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
