// Package deals scores club offers: package value, the agent's commission,
// the fee cap check and rule-based red flags. The AI review lives in package ai.
package deals

import (
	"fmt"
	"strings"

	"github.com/launchit/launchit/apps/agentdesk/model"
)

// FeeCaps are the service-fee caps from the FIFA Football Agent Regulations
// (FFAR, art. 15). FIFA suspended enforcement of the caps worldwide pending
// court cases, and national rules (e.g. the FA's) differ, so the app treats
// them as advisory. Verify with counsel before relying on them.
type FeeCaps struct {
	// ThresholdEUR approximates the FFAR's USD 200,000 annual remuneration
	// threshold in euros. GUESS: set it from the current exchange rate.
	ThresholdEUR     int64
	LowPct           float64 // player or engaging club, remuneration <= threshold
	HighPct          float64 // player or engaging club, remuneration > threshold
	DualLowPct       float64
	DualHighPct      float64
	ReleasingClubPct float64 // of the transfer fee
	Enforced         bool    // false: breaches are warnings, not blockers
}

// DefaultCaps mirrors the FFAR numbers as published in 2023.
var DefaultCaps = FeeCaps{
	ThresholdEUR: 185000, LowPct: 5, HighPct: 3, DualLowPct: 10, DualHighPct: 6,
	ReleasingClubPct: 10, Enforced: false,
}

// CapPct returns the cap that applies to an offer, in percent.
func (c FeeCaps) CapPct(o model.Offer) float64 {
	high := o.AnnualWageEUR > c.ThresholdEUR
	switch o.Representing {
	case "releasing_club":
		return c.ReleasingClubPct
	case "dual":
		if high {
			return c.DualHighPct
		}
		return c.DualLowPct
	default:
		if high {
			return c.HighPct
		}
		return c.LowPct
	}
}

// CommissionBase is the amount the agent's percentage applies to: the
// releasing club pays on the transfer fee, everyone else on the player's
// gross remuneration over the contract.
func CommissionBase(o model.Offer) int64 {
	if o.Representing == "releasing_club" {
		return o.TransferFeeEUR
	}
	return int64(float64(o.AnnualWageEUR)*o.Years) + o.SigningBonusEUR + o.LoyaltyBonusEUR
}

// Commission is the agent's fee on an offer.
func Commission(o model.Offer) int64 {
	return int64(float64(CommissionBase(o)) * o.AgentFeePct / 100)
}

// Flag is one finding about an offer.
type Flag struct {
	Level string `json:"level"` // info | warn | critical
	Text  string `json:"text"`
}

// Analysis summarises one offer.
type Analysis struct {
	OfferID          string   `json:"offer_id"`
	ClubID           string   `json:"club_id"`
	GuaranteedEUR    int64    `json:"guaranteed_eur"` // wages over term + signing + loyalty
	MaxEUR           int64    `json:"max_eur"`        // guaranteed + all performance bonuses
	PerSeasonEUR     int64    `json:"per_season_eur"`
	CommissionEUR    int64    `json:"commission_eur"`
	CapPct           float64  `json:"cap_pct"`
	CapCommissionEUR int64    `json:"cap_commission_eur"`
	Flags            []Flag   `json:"flags"`
	Best             []string `json:"best,omitempty"` // fields where this offer leads
}

// Analyze scores one offer for a player.
func Analyze(p *model.Player, o model.Offer, caps FeeCaps) Analysis {
	guaranteed := int64(float64(o.AnnualWageEUR)*o.Years) + o.SigningBonusEUR + o.LoyaltyBonusEUR
	a := Analysis{
		OfferID:       o.ID,
		ClubID:        o.ClubID,
		GuaranteedEUR: guaranteed,
		MaxEUR:        guaranteed + int64(float64(o.PerformanceBonusEUR)*o.Years),
		CommissionEUR: Commission(o),
		CapPct:        caps.CapPct(o),
	}
	if o.Years > 0 {
		a.PerSeasonEUR = int64(float64(a.MaxEUR) / o.Years)
	}
	a.CapCommissionEUR = int64(float64(CommissionBase(o)) * a.CapPct / 100)
	a.Flags = Flags(p, o, caps)
	return a
}

// Flags applies the rule-based red-flag checks.
func Flags(p *model.Player, o model.Offer, caps FeeCaps) []Flag {
	var f []Flag
	add := func(level, format string, args ...any) { f = append(f, Flag{level, fmt.Sprintf(format, args...)}) }

	if cap := caps.CapPct(o); o.AgentFeePct > cap {
		lvl := "warn"
		if caps.Enforced {
			lvl = "critical"
		}
		add(lvl, "Agent fee %.1f%% is above the %.1f%% FFAR cap for this case (caps currently advisory, check national rules).", o.AgentFeePct, cap)
	}
	if o.Representing == "dual" {
		add("warn", "Dual representation needs prior written consent from both parties.")
	}
	if o.Years > 0 && o.Years < 2 {
		add("warn", "Short contract (%.1f years) gives little security.", o.Years)
	}
	if o.Years > 5 {
		add("warn", "Contract over 5 years: FIFA RSTP limits professional contracts to 5 years.")
	}
	if p != nil && p.AnnualWageEUR > 0 && o.AnnualWageEUR > 0 && o.AnnualWageEUR < p.AnnualWageEUR {
		add("warn", "Base wage is %d%% below the player's current wage.", 100-int(100*o.AnnualWageEUR/p.AnnualWageEUR))
	}
	if o.ReleaseClauseEUR == 0 && o.Years >= 3 {
		add("info", "No release clause on a %.0f-year deal: the club controls any future move.", o.Years)
	}
	if p != nil && o.ReleaseClauseEUR > 0 && p.MarketValueEUR > 0 && o.ReleaseClauseEUR > 4*p.MarketValueEUR {
		add("info", "Release clause is more than 4x current market value, so it is unlikely to be triggered.")
	}
	guaranteedPerSeason := o.AnnualWageEUR
	if o.PerformanceBonusEUR > 0 && guaranteedPerSeason > 0 && o.PerformanceBonusEUR*100/(o.PerformanceBonusEUR+guaranteedPerSeason) > 40 {
		add("warn", "Over 40%% of the package per season depends on performance bonuses.")
	}
	if o.SellOnPct > 30 {
		add("info", "Sell-on of %.0f%% may make the next buyer pay more, which can slow a future move.", o.SellOnPct)
	}
	for _, c := range o.Clauses {
		lc := strings.ToLower(c)
		switch {
		case strings.Contains(lc, "unilateral") || strings.Contains(lc, "club option"):
			add("warn", "Clause %q gives the club a one-sided option; check it is balanced (FIFA DRC case law is wary of these).", c)
		case strings.Contains(lc, "image right"):
			add("info", "Image rights clause %q: check the split and who controls sponsorship.", c)
		case strings.Contains(lc, "relegation") && strings.Contains(lc, "wage"):
			add("info", "Relegation wage cut in %q: confirm the percentage.", c)
		}
	}
	return f
}

// Compare analyses every offer in a deal and marks which offer leads on each
// headline figure.
func Compare(p *model.Player, d model.Deal, caps FeeCaps) []Analysis {
	out := make([]Analysis, len(d.Offers))
	for i, o := range d.Offers {
		out[i] = Analyze(p, o, caps)
	}
	mark := func(name string, val func(a Analysis, o model.Offer) float64) {
		best, bi := -1.0, -1
		for i := range out {
			if v := val(out[i], d.Offers[i]); v > best {
				best, bi = v, i
			}
		}
		if bi >= 0 && best > 0 && len(out) > 1 {
			out[bi].Best = append(out[bi].Best, name)
		}
	}
	mark("guaranteed", func(a Analysis, _ model.Offer) float64 { return float64(a.GuaranteedEUR) })
	mark("max", func(a Analysis, _ model.Offer) float64 { return float64(a.MaxEUR) })
	mark("commission", func(a Analysis, _ model.Offer) float64 { return float64(a.CommissionEUR) })
	mark("fee", func(_ Analysis, o model.Offer) float64 { return float64(o.TransferFeeEUR) })
	return out
}
