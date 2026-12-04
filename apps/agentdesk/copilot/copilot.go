// Package copilot matches club needs to the agent's players. Matching is
// rule-based and deterministic; package ai turns matches into pitch drafts.
package copilot

import (
	"fmt"
	"sort"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/model"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

// Match is one player suggested for one club.
type Match struct {
	PlayerID string   `json:"player_id"`
	Player   string   `json:"player"`
	ClubID   string   `json:"club_id"`
	Club     string   `json:"club"`
	Position string   `json:"position"`
	Score    int      `json:"score"`
	Reasons  []string `json:"reasons"`
	Signals  []string `json:"signals"`           // signal ids behind the match
	Contact  string   `json:"contact,omitempty"` // warmest contact at the club
}

// signalWindow is how far back the copilot reads news.
const signalWindow = 21 * 24 * time.Hour

var budgetCeiling = map[string]int64{"low": 3_000_000, "mid": 15_000_000, "high": 1 << 62}

// Matches returns ranked player-club matches for today.
func Matches(d store.Data, now time.Time) []Match {
	type need struct {
		reasons []string
		signals []string
		weight  int
	}
	needs := map[string]map[string]*need{} // club -> position -> need
	get := func(club, pos string) *need {
		if needs[club] == nil {
			needs[club] = map[string]*need{}
		}
		if needs[club][pos] == nil {
			needs[club][pos] = &need{}
		}
		return needs[club][pos]
	}
	for _, c := range d.Clubs {
		for _, pos := range c.Needs {
			n := get(c.ID, pos)
			n.weight += 20
			n.reasons = append(n.reasons, "listed need at "+pos)
		}
	}
	for _, s := range d.Signals {
		if s.Position == "" || now.Sub(s.Date.Time) > signalWindow {
			continue
		}
		n := get(s.ClubID, s.Position)
		w := map[string]int{"injury": 35, "departure": 35, "need": 30, "coach_change": 15, "budget": 10}[s.Kind]
		if w == 0 {
			w = 10
		}
		n.weight += w
		n.reasons = append(n.reasons, s.Summary)
		n.signals = append(n.signals, s.ID)
	}

	var out []Match
	for clubID, byPos := range needs {
		club := store.Find(d.Clubs, clubID, store.ClubID)
		if club == nil {
			continue
		}
		for pos, n := range byPos {
			for _, p := range d.Players {
				if p.Position != pos || p.ClubID == clubID {
					continue
				}
				m := Match{PlayerID: p.ID, Player: p.Name, ClubID: clubID, Club: club.Name, Position: pos,
					Score: n.weight, Reasons: append([]string(nil), n.reasons...), Signals: n.signals}
				if !p.ContractUntil.IsZero() {
					if days := p.ContractUntil.DaysUntil(now); days < 365 {
						m.Score += 20
						m.Reasons = append(m.Reasons, fmt.Sprintf("contract ends %s (cheaper or free)", p.ContractUntil))
					} else if days < 548 {
						m.Score += 10
						m.Reasons = append(m.Reasons, "contract under 18 months left")
					}
				}
				if ceil, ok := budgetCeiling[club.BudgetTier]; ok && p.MarketValueEUR > 0 {
					if p.MarketValueEUR <= ceil {
						m.Score += 10
					} else {
						m.Score -= 25
						m.Reasons = append(m.Reasons, "value likely above club budget")
					}
				}
				if age := p.Age(now); age > 0 && age <= 23 {
					m.Score += 5
					m.Reasons = append(m.Reasons, fmt.Sprintf("age %d, resale upside", age))
				}
				if c := warmest(d.Contacts, clubID); c != nil {
					m.Contact = fmt.Sprintf("%s (%s, warmth %d/5)", c.Name, c.Role, c.Warmth)
					m.Score += c.Warmth * 3
				}
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Player+out[i].Club < out[j].Player+out[j].Club
	})
	return out
}

func warmest(cs []model.Contact, clubID string) *model.Contact {
	var best *model.Contact
	for i := range cs {
		if cs[i].ClubID == clubID && (best == nil || cs[i].Warmth > best.Warmth) {
			best = &cs[i]
		}
	}
	return best
}

// TemplatePitch is the pitch used when no Claude API key is configured.
func TemplatePitch(d store.Data, m Match) string {
	p := d.PlayerByID(m.PlayerID)
	if p == nil {
		return ""
	}
	to := "Hello"
	if c := warmest(d.Contacts, m.ClubID); c != nil {
		to = "Hi " + c.Name
	}
	return fmt.Sprintf("%s,\n\nI understand %s may be looking at the %s position. I represent %s (%s, age %d), currently at %s, contract until %s.\n\nHappy to share video and data, and to talk terms whenever suits.\n\nBest regards,\n%s",
		to, m.Club, m.Position, p.Name, p.Position, p.Age(time.Now()), nonEmpty(d.ClubName(p.ClubID), "their current club"), nonEmpty(p.ContractUntil.String(), "n/a"), nonEmpty(d.Profile.Name, "Your agent"))
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
