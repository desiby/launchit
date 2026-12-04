// Package compliance checks mandates, the agent's licence and deals against
// the FIFA Football Agent Regulations (FFAR). The rule set is a starting
// point written from the published FFAR text; it is not legal advice and
// national associations add their own rules.
package compliance

import (
	"fmt"
	"sort"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/deals"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

// Alert is one item on the compliance board.
type Alert struct {
	Level   string `json:"level"`   // critical | warn | info
	Rule    string `json:"rule"`    // short rule id
	Subject string `json:"subject"` // who or what it is about
	Text    string `json:"text"`
	Due     string `json:"due,omitempty"`  // date by which to act
	Link    string `json:"link,omitempty"` // ui anchor, e.g. "player:pl_x"
}

const (
	mandateWarnDays   = 90 // renewal window
	maxMandateMonths  = 24 // FFAR art. 12: max two years
	lodgeDeadlineDays = 14 // GUESS: FFAR requires upload to the FIFA Agent Platform within 14 days
	licenceWarnDays   = 60
	filingWarnDays    = 14 // GUESS: time to declare a signed deal
)

// Check runs every rule over the data.
func Check(d store.Data, caps deals.FeeCaps, now time.Time) []Alert {
	var out []Alert
	add := func(a Alert) { out = append(out, a) }

	// Licence and CPD.
	pr := d.Profile
	if pr.LicenceNumber == "" {
		add(Alert{Level: "warn", Rule: "licence", Subject: "Your licence", Text: "No FIFA agent licence number on file. Add it in Settings."})
	} else if !pr.LicenceExpiry.IsZero() {
		if days := pr.LicenceExpiry.DaysUntil(now); days < 0 {
			add(Alert{Level: "critical", Rule: "licence", Subject: "Your licence", Text: "Your FIFA agent licence has expired. You may not carry out agent services.", Due: pr.LicenceExpiry.String()})
		} else if days <= licenceWarnDays {
			add(Alert{Level: "warn", Rule: "licence", Subject: "Your licence", Text: fmt.Sprintf("Licence expires in %d days.", days), Due: pr.LicenceExpiry.String()})
		}
	}
	if pr.CPDRequired > 0 && pr.CPDHours < pr.CPDRequired {
		a := Alert{Level: "info", Rule: "cpd", Subject: "Your licence", Text: fmt.Sprintf("CPD: %.0f of %.0f hours done.", pr.CPDHours, pr.CPDRequired), Due: pr.CPDDeadline.String()}
		if !pr.CPDDeadline.IsZero() && pr.CPDDeadline.DaysUntil(now) <= 60 {
			a.Level = "warn"
		}
		add(a)
	}

	// Mandates.
	active := map[string]bool{}
	for _, m := range d.Mandates {
		p := d.PlayerByID(m.PlayerID)
		name := m.PlayerID
		if p != nil {
			name = p.Name
		}
		link := "player:" + m.PlayerID
		if !m.End.IsZero() {
			days := m.End.DaysUntil(now)
			switch {
			case days < 0:
				add(Alert{Level: "critical", Rule: "mandate_expired", Subject: name, Text: "Representation agreement has expired. You cannot act for this player until it is renewed.", Due: m.End.String(), Link: link})
			case days <= mandateWarnDays:
				add(Alert{Level: "warn", Rule: "mandate_expiring", Subject: name, Text: fmt.Sprintf("Representation agreement ends in %d days. Start the renewal talk.", days), Due: m.End.String(), Link: link})
			}
			if days >= 0 && !m.Start.After(now) {
				active[m.PlayerID] = true
			}
		}
		if !m.Start.IsZero() && !m.End.IsZero() && m.End.After(m.Start.AddDate(0, maxMandateMonths, 1)) {
			add(Alert{Level: "critical", Rule: "mandate_term", Subject: name, Text: "Agreement runs longer than two years, the FFAR maximum. Shorten it.", Link: link})
		}
		if p != nil && p.Age(now) < 18 && !m.ParentalConsent {
			add(Alert{Level: "critical", Rule: "minor_consent", Subject: name, Text: "Player is a minor: the agreement needs written consent from a legal guardian.", Link: link})
		}
		if p != nil && p.Age(now) < 18 {
			add(Alert{Level: "info", Rule: "minor_fee", Subject: name, Text: "Minor client: FFAR restricts service fees and approaches for minors. Check before invoicing.", Link: link})
		}
		if m.LodgedAt.IsZero() && !m.Start.IsZero() {
			due := m.Start.AddDate(0, 0, lodgeDeadlineDays)
			lvl := "warn"
			if now.After(due) {
				lvl = "critical"
			}
			add(Alert{Level: lvl, Rule: "mandate_lodge", Subject: name, Text: "Upload the representation agreement to the FIFA Agent Platform.", Due: due.Format("2006-01-02"), Link: link})
		}
	}

	// Deals.
	for _, dl := range d.Deals {
		p := d.PlayerByID(dl.PlayerID)
		name := dl.PlayerID
		if p != nil {
			name = p.Name
		}
		link := "deal:" + dl.ID
		if (dl.Stage == "offer" || dl.Stage == "agreed" || dl.Stage == "signed") && !active[dl.PlayerID] {
			add(Alert{Level: "critical", Rule: "no_mandate", Subject: name, Text: "Deal is live but there is no active representation agreement for this player.", Link: link})
		}
		if dl.Stage == "signed" && dl.FiledAt.IsZero() {
			add(Alert{Level: "warn", Rule: "filing", Subject: name, Text: fmt.Sprintf("Signed deal not yet declared: record the transaction and your fee in the FIFA Agent Platform / Clearing House (target %d days).", filingWarnDays), Link: link})
		}
		for _, o := range dl.Offers {
			if cap := caps.CapPct(o); o.AgentFeePct > cap {
				lvl := "warn"
				if caps.Enforced {
					lvl = "critical"
				}
				add(Alert{Level: lvl, Rule: "fee_cap", Subject: name + " / " + d.ClubName(o.ClubID), Text: fmt.Sprintf("Fee %.1f%% above the %.1f%% FFAR cap (caps suspended by FIFA pending litigation; national rules may apply).", o.AgentFeePct, cap), Link: link})
			}
			if o.Representing == "dual" {
				add(Alert{Level: "info", Rule: "dual", Subject: name + " / " + d.ClubName(o.ClubID), Text: "Dual representation: keep both parties' written consent on file.", Link: link})
			}
		}
	}

	rank := map[string]int{"critical": 0, "warn": 1, "info": 2}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Level] != rank[out[j].Level] {
			return rank[out[i].Level] < rank[out[j].Level]
		}
		return out[i].Due < out[j].Due
	})
	return out
}
