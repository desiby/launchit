// Package seed fills an empty store with fictional demo data so the
// workspace has something to show on first run. All names are made up.
package seed

import (
	"time"

	"github.com/launchit/launchit/apps/agentdesk/model"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

func d(t time.Time) model.Date {
	return model.Date{Time: time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)}
}

func history(now time.Time, values ...int64) []model.ValuePoint {
	out := make([]model.ValuePoint, len(values))
	for i, v := range values {
		out[i] = model.ValuePoint{Date: d(now.AddDate(0, -3*(len(values)-1-i), 0)), ValueEUR: v}
	}
	return out
}

// Demo returns the demo data set relative to now.
func Demo(now time.Time) store.Data {
	day := func(n int) model.Date { return d(now.AddDate(0, 0, n)) }
	month := func(n int) model.Date { return d(now.AddDate(0, n, 0)) }
	born := func(age int) model.Date { return d(now.AddDate(-age, -2, 0)) }
	return store.Data{
		Profile: model.Profile{Name: "Alex Moreau", Agency: "Moreau Sports Management", LicenceNumber: "202300000", LicenceExpiry: month(14),
			CPDHours: 6, CPDRequired: 10, CPDDeadline: month(2)},
		Clubs: []model.Club{
			{ID: "cl_rivergate", Name: "Rivergate FC", League: "Championship", Country: "England", BudgetTier: "mid", Needs: []string{"CB"}},
			{ID: "cl_nordhavn", Name: "Nordhavn BK", League: "Superliga", Country: "Denmark", BudgetTier: "low"},
			{ID: "cl_valmonte", Name: "CD Valmonte", League: "LaLiga 2", Country: "Spain", BudgetTier: "mid", Needs: []string{"W"}},
			{ID: "cl_aurelia", Name: "Aurelia Calcio", League: "Serie A", Country: "Italy", BudgetTier: "high"},
			{ID: "cl_lisboa", Name: "Atlético Ribeira", League: "Liga Portugal", Country: "Portugal", BudgetTier: "mid"},
		},
		Players: []model.Player{
			{ID: "pl_okafor", Name: "Daniel Okafor", Position: "CB", ClubID: "cl_nordhavn", Nationality: "Nigeria", BirthDate: born(22), ContractUntil: month(7),
				MarketValueEUR: 2_800_000, AnnualWageEUR: 240_000, Foot: "right", ValueHistory: history(now, 900_000, 1_400_000, 1_800_000, 2_300_000, 2_800_000)},
			{ID: "pl_silva", Name: "Tiago Silva Mendes", Position: "W", ClubID: "cl_lisboa", Nationality: "Portugal", BirthDate: born(24), ContractUntil: month(20),
				MarketValueEUR: 6_500_000, AnnualWageEUR: 520_000, Foot: "left", ValueHistory: history(now, 7_000_000, 7_200_000, 6_900_000, 6_400_000, 6_500_000)},
			{ID: "pl_larsen", Name: "Emil Larsen", Position: "ST", ClubID: "cl_nordhavn", Nationality: "Denmark", BirthDate: born(19), ContractUntil: month(30),
				MarketValueEUR: 1_500_000, AnnualWageEUR: 90_000, Foot: "right", ValueHistory: history(now, 200_000, 350_000, 600_000, 1_100_000, 1_500_000)},
			{ID: "pl_haddad", Name: "Yacine Haddad", Position: "CM", ClubID: "cl_aurelia", Nationality: "Algeria", BirthDate: born(29), ContractUntil: month(11),
				MarketValueEUR: 9_000_000, AnnualWageEUR: 1_900_000, Foot: "right", ValueHistory: history(now, 14_000_000, 13_000_000, 11_000_000, 10_000_000, 9_000_000)},
			{ID: "pl_brandt", Name: "Jonas Brandt", Position: "GK", ClubID: "cl_rivergate", Nationality: "Germany", BirthDate: born(17), ContractUntil: month(18),
				MarketValueEUR: 400_000, AnnualWageEUR: 30_000, Foot: "left", ValueHistory: history(now, 100_000, 150_000, 250_000, 300_000, 400_000)},
		},
		Contacts: []model.Contact{
			{ID: "ct_1", Name: "Sarah Whitlock", ClubID: "cl_rivergate", Role: "Sporting director", Warmth: 4, LastContact: day(-12), Email: "s.whitlock@example.com"},
			{ID: "ct_2", Name: "Javier Ortún", ClubID: "cl_valmonte", Role: "Chief scout", Warmth: 3, LastContact: day(-40)},
			{ID: "ct_3", Name: "Marco Bellini", ClubID: "cl_aurelia", Role: "Director of football", Warmth: 2, LastContact: day(-95)},
			{ID: "ct_4", Name: "Rui Fonseca", ClubID: "cl_lisboa", Role: "Head of recruitment", Warmth: 5, LastContact: day(-3)},
		},
		Signals: []model.Signal{
			{ID: "sg_1", ClubID: "cl_rivergate", Kind: "injury", Position: "CB", Summary: "First-choice centre-back out 4 months with a knee ligament injury", Date: day(-1), Source: "club statement"},
			{ID: "sg_2", ClubID: "cl_aurelia", Kind: "coach_change", Position: "W", Summary: "New head coach plays 4-3-3 and wants pace on the left wing", Date: day(-2), Source: "press conference"},
			{ID: "sg_3", ClubID: "cl_valmonte", Kind: "budget", Summary: "Owner approved extra €8m for the January window", Date: day(-4), Source: "local press"},
			{ID: "sg_4", ClubID: "cl_lisboa", Kind: "departure", Position: "ST", Summary: "Top scorer agreed a move abroad, replacement needed", Date: day(-5), Source: "contact"},
		},
		Mandates: []model.Mandate{
			{ID: "md_1", PlayerID: "pl_okafor", Start: month(-22), End: day(45), Exclusive: true, LodgedAt: month(-22)},
			{ID: "md_2", PlayerID: "pl_silva", Start: month(-6), End: month(18), Exclusive: true, LodgedAt: month(-6)},
			{ID: "md_3", PlayerID: "pl_larsen", Start: day(-9), End: d(now.AddDate(0, 24, -9)), Exclusive: true},
			{ID: "md_4", PlayerID: "pl_haddad", Start: month(-25), End: day(-10), Exclusive: false, LodgedAt: month(-25)},
			{ID: "md_5", PlayerID: "pl_brandt", Start: month(-3), End: month(21), Exclusive: true, LodgedAt: month(-3)},
		},
		Deals: []model.Deal{
			{ID: "dl_okafor", PlayerID: "pl_okafor", Type: "transfer", Stage: "offer", CreatedAt: now.AddDate(0, 0, -20), Offers: []model.Offer{
				{ID: "of_1", ClubID: "cl_rivergate", ReceivedAt: day(-6), TransferFeeEUR: 3_500_000, AnnualWageEUR: 600_000, Years: 4, SigningBonusEUR: 150_000,
					PerformanceBonusEUR: 120_000, ReleaseClauseEUR: 0, SellOnPct: 15, AgentFeePct: 3, Representing: "player",
					Clauses: []string{"Club option to extend by 1 year", "20% wage cut on relegation"}},
				{ID: "of_2", ClubID: "cl_valmonte", ReceivedAt: day(-2), TransferFeeEUR: 3_000_000, AnnualWageEUR: 480_000, Years: 3, SigningBonusEUR: 300_000,
					PerformanceBonusEUR: 200_000, ReleaseClauseEUR: 15_000_000, SellOnPct: 10, AgentFeePct: 5, Representing: "player",
					Clauses: []string{"Image rights split 50/50"}},
			}},
			{ID: "dl_haddad", PlayerID: "pl_haddad", Type: "renewal", Stage: "talks", CreatedAt: now.AddDate(0, 0, -8), Offers: []model.Offer{
				{ID: "of_3", ClubID: "cl_aurelia", ReceivedAt: day(-8), AnnualWageEUR: 1_600_000, Years: 2, LoyaltyBonusEUR: 200_000, AgentFeePct: 3, Representing: "player"},
			}},
		},
	}
}
