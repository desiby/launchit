// Package model holds agentdesk's data types. Money is stored as whole euros.
package model

import "time"

// Date is a calendar day encoded as "2006-01-02" in JSON.
type Date struct{ time.Time }

const dateLayout = "2006-01-02"

func NewDate(y int, m time.Month, d int) Date { return Date{time.Date(y, m, d, 0, 0, 0, 0, time.UTC)} }

func ParseDate(s string) (Date, error) {
	t, err := time.Parse(dateLayout, s)
	return Date{t}, err
}

func (d Date) MarshalJSON() ([]byte, error) {
	if d.IsZero() {
		return []byte(`""`), nil
	}
	return []byte(`"` + d.Format(dateLayout) + `"`), nil
}

func (d *Date) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == `""` || s == "null" {
		d.Time = time.Time{}
		return nil
	}
	if len(s) >= 2 && s[0] == '"' {
		s = s[1 : len(s)-1]
	}
	if len(s) > 10 { // accept full timestamps too
		s = s[:10]
	}
	t, err := time.Parse(dateLayout, s)
	d.Time = t
	return err
}

func (d Date) String() string {
	if d.IsZero() {
		return ""
	}
	return d.Format(dateLayout)
}

// DaysUntil returns whole days from now to d (negative if d is past).
func (d Date) DaysUntil(now time.Time) int {
	n := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return int(d.Sub(n).Hours() / 24)
}

// Positions used across the app.
var Positions = []string{"GK", "CB", "FB", "DM", "CM", "AM", "W", "ST"}

type ValuePoint struct {
	Date     Date  `json:"date"`
	ValueEUR int64 `json:"value_eur"`
}

type Player struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	Position       string       `json:"position"`
	ClubID         string       `json:"club_id,omitempty"`
	Nationality    string       `json:"nationality,omitempty"`
	BirthDate      Date         `json:"birth_date"`
	ContractUntil  Date         `json:"contract_until"`
	MarketValueEUR int64        `json:"market_value_eur"`
	AnnualWageEUR  int64        `json:"annual_wage_eur"`
	Foot           string       `json:"foot,omitempty"`
	Notes          string       `json:"notes,omitempty"`
	ValueHistory   []ValuePoint `json:"value_history,omitempty"`
}

// Age in whole years on now.
func (p Player) Age(now time.Time) int {
	if p.BirthDate.IsZero() {
		return 0
	}
	a := now.Year() - p.BirthDate.Year()
	if now.YearDay() < p.BirthDate.YearDay() {
		a--
	}
	return a
}

type Club struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	League     string   `json:"league,omitempty"`
	Country    string   `json:"country,omitempty"`
	BudgetTier string   `json:"budget_tier,omitempty"` // low | mid | high
	Needs      []string `json:"needs,omitempty"`       // positions
}

type Contact struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ClubID      string `json:"club_id,omitempty"`
	Role        string `json:"role,omitempty"` // sporting director, scout, coach...
	Email       string `json:"email,omitempty"`
	Phone       string `json:"phone,omitempty"`
	Warmth      int    `json:"warmth"` // 1 cold .. 5 close
	LastContact Date   `json:"last_contact"`
	Notes       string `json:"notes,omitempty"`
}

// Signal is a piece of club news the copilot reads: an injury, a coaching
// change, a budget move or a stated need.
type Signal struct {
	ID       string `json:"id"`
	ClubID   string `json:"club_id"`
	Kind     string `json:"kind"` // injury | coach_change | budget | need | departure
	Position string `json:"position,omitempty"`
	Summary  string `json:"summary"`
	Date     Date   `json:"date"`
	Source   string `json:"source,omitempty"`
}

// Deal stages.
var Stages = []string{"prospect", "talks", "offer", "agreed", "signed", "lost"}

type Deal struct {
	ID        string    `json:"id"`
	PlayerID  string    `json:"player_id"`
	Type      string    `json:"type"`  // transfer | loan | free | renewal
	Stage     string    `json:"stage"` // see Stages
	Offers    []Offer   `json:"offers"`
	FiledAt   Date      `json:"filed_at"` // date the deal was declared to FIFA / the association
	Notes     string    `json:"notes,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Offer is one club's proposal inside a deal.
type Offer struct {
	ID                  string   `json:"id"`
	ClubID              string   `json:"club_id"`
	ReceivedAt          Date     `json:"received_at"`
	TransferFeeEUR      int64    `json:"transfer_fee_eur"`
	AnnualWageEUR       int64    `json:"annual_wage_eur"`
	Years               float64  `json:"years"`
	SigningBonusEUR     int64    `json:"signing_bonus_eur"`
	LoyaltyBonusEUR     int64    `json:"loyalty_bonus_eur"`
	PerformanceBonusEUR int64    `json:"performance_bonus_eur"` // max per season
	ReleaseClauseEUR    int64    `json:"release_clause_eur"`
	SellOnPct           float64  `json:"sell_on_pct"`
	AgentFeePct         float64  `json:"agent_fee_pct"`
	Representing        string   `json:"representing"` // player | engaging_club | dual | releasing_club
	Clauses             []string `json:"clauses,omitempty"`
	Notes               string   `json:"notes,omitempty"`
	AIReview            string   `json:"ai_review,omitempty"`
}

// Mandate is a representation agreement between the agent and a client.
type Mandate struct {
	ID              string `json:"id"`
	PlayerID        string `json:"player_id"`
	Start           Date   `json:"start"`
	End             Date   `json:"end"`
	Exclusive       bool   `json:"exclusive"`
	ParentalConsent bool   `json:"parental_consent"`
	LodgedAt        Date   `json:"lodged_at"` // uploaded to the FIFA Agent Platform
	Notes           string `json:"notes,omitempty"`
}

// Profile is the agent's own licence data.
type Profile struct {
	Name          string  `json:"name"`
	Agency        string  `json:"agency,omitempty"`
	LicenceNumber string  `json:"licence_number,omitempty"`
	LicenceExpiry Date    `json:"licence_expiry"`
	CPDHours      float64 `json:"cpd_hours"`
	CPDRequired   float64 `json:"cpd_required"`
	CPDDeadline   Date    `json:"cpd_deadline"`
}
