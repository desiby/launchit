// Package web serves agentdesk's JSON API and the embedded single-page UI.
package web

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/ai"
	"github.com/launchit/launchit/apps/agentdesk/compliance"
	"github.com/launchit/launchit/apps/agentdesk/copilot"
	"github.com/launchit/launchit/apps/agentdesk/deals"
	"github.com/launchit/launchit/apps/agentdesk/model"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

//go:embed index.html
var index []byte

type Server struct {
	Store    *store.Store
	AI       *ai.Client
	Caps     deals.FeeCaps
	Password string           // optional basic-auth password
	Now      func() time.Time // for tests
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Handler returns the full HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /{$}", s.ui)
	mux.HandleFunc("GET /api/dashboard", s.dashboard)
	mux.HandleFunc("PUT /api/profile", s.putProfile)
	for _, kind := range []string{"players", "clubs", "contacts", "signals", "mandates", "deals"} {
		mux.HandleFunc("POST /api/"+kind, s.upsert(kind))
		mux.HandleFunc("DELETE /api/"+kind+"/{id}", s.remove(kind))
	}
	mux.HandleFunc("POST /api/deals/{id}/offers", s.upsertOffer)
	mux.HandleFunc("DELETE /api/deals/{id}/offers/{oid}", s.removeOffer)
	mux.HandleFunc("POST /api/ai/pitch", s.aiPitch)
	mux.HandleFunc("POST /api/ai/brief", s.aiBrief)
	mux.HandleFunc("POST /api/ai/review", s.aiReview)
	mux.HandleFunc("POST /api/ai/signals", s.aiSignals)
	return s.auth(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	if s.Password == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		_, pw, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(s.Password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="agentdesk"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
	w.Write(index)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// DealView is a deal with its offer analyses.
type DealView struct {
	model.Deal
	Analyses []deals.Analysis `json:"analyses"`
}

// Dashboard is everything the UI renders.
type Dashboard struct {
	store.Data
	Deals     []DealView         `json:"deals"`
	Alerts    []compliance.Alert `json:"alerts"`
	Matches   []copilot.Match    `json:"matches"`
	AIEnabled bool               `json:"ai_enabled"`
	AIModel   string             `json:"ai_model"`
	Caps      deals.FeeCaps      `json:"caps"`
	Today     string             `json:"today"`
}

func (s *Server) build() Dashboard {
	d := s.Store.Snapshot()
	now := s.now()
	store.SortSignals(d.Signals)
	views := make([]DealView, len(d.Deals))
	for i, dl := range d.Deals {
		views[i] = DealView{Deal: dl, Analyses: deals.Compare(d.PlayerByID(dl.PlayerID), dl, s.Caps)}
	}
	return Dashboard{Data: d, Deals: views, Alerts: compliance.Check(d, s.Caps, now), Matches: copilot.Matches(d, now),
		AIEnabled: s.AI.Enabled(), AIModel: s.AI.Model(), Caps: s.Caps, Today: now.Format("2006-01-02")}
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, s.build()) }

func (s *Server) putProfile(w http.ResponseWriter, r *http.Request) {
	var p model.Profile
	if err := decode(r, &p); err != nil {
		fail(w, 400, err)
		return
	}
	s.Store.Update(func(d *store.Data) error { d.Profile = p; return nil })
	writeJSON(w, 200, p)
}

var (
	errMissing = errors.New("name or required reference missing")
	errBadID   = errors.New("ids may only contain letters, digits, - and _")
	idRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// validIDs rejects ids that could break out of HTML attributes in the UI.
func validIDs(ids ...string) error {
	for _, id := range ids {
		if id != "" && !idRe.MatchString(id) {
			return errBadID
		}
	}
	return nil
}

func (s *Server) upsert(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var out any
		var err error
		switch kind {
		case "players":
			var v model.Player
			if err = decode(r, &v); err == nil {
				if err = validIDs(v.ID, v.ClubID); err != nil {
					break
				}
				if v.Name == "" {
					err = errMissing
				} else {
					if v.ID == "" {
						v.ID = store.NewID("pl")
					}
					err = s.Store.Update(func(d *store.Data) error {
						// Keep a value history point whenever the market value changes.
						if old := d.PlayerByID(v.ID); old != nil {
							if v.ValueHistory == nil {
								v.ValueHistory = old.ValueHistory
							}
							if old.MarketValueEUR != v.MarketValueEUR && v.MarketValueEUR > 0 {
								v.ValueHistory = append(v.ValueHistory, model.ValuePoint{Date: model.Date{Time: s.now().UTC().Truncate(24 * time.Hour)}, ValueEUR: v.MarketValueEUR})
							}
						} else if v.MarketValueEUR > 0 && len(v.ValueHistory) == 0 {
							v.ValueHistory = []model.ValuePoint{{Date: model.Date{Time: s.now().UTC().Truncate(24 * time.Hour)}, ValueEUR: v.MarketValueEUR}}
						}
						d.Players = store.Upsert(d.Players, v, store.PlayerID)
						return nil
					})
					out = v
				}
			}
		case "clubs":
			var v model.Club
			if err = decode(r, &v); err == nil {
				if err = validIDs(v.ID); err != nil {
					break
				}
				if v.Name == "" {
					err = errMissing
				} else {
					if v.ID == "" {
						v.ID = store.NewID("cl")
					}
					err = s.Store.Update(func(d *store.Data) error { d.Clubs = store.Upsert(d.Clubs, v, store.ClubID); return nil })
					out = v
				}
			}
		case "contacts":
			var v model.Contact
			if err = decode(r, &v); err == nil {
				if err = validIDs(v.ID, v.ClubID); err != nil {
					break
				}
				if v.Name == "" {
					err = errMissing
				} else {
					if v.ID == "" {
						v.ID = store.NewID("ct")
					}
					err = s.Store.Update(func(d *store.Data) error { d.Contacts = store.Upsert(d.Contacts, v, store.ContactID); return nil })
					out = v
				}
			}
		case "signals":
			var v model.Signal
			if err = decode(r, &v); err == nil {
				if err = validIDs(v.ID, v.ClubID); err != nil {
					break
				}
				if v.ClubID == "" || v.Summary == "" {
					err = errMissing
				} else {
					if v.ID == "" {
						v.ID = store.NewID("sg")
					}
					if v.Date.IsZero() {
						v.Date = model.Date{Time: s.now().UTC().Truncate(24 * time.Hour)}
					}
					err = s.Store.Update(func(d *store.Data) error { d.Signals = store.Upsert(d.Signals, v, store.SignalID); return nil })
					out = v
				}
			}
		case "mandates":
			var v model.Mandate
			if err = decode(r, &v); err == nil {
				if err = validIDs(v.ID, v.PlayerID); err != nil {
					break
				}
				if v.PlayerID == "" {
					err = errMissing
				} else {
					if v.ID == "" {
						v.ID = store.NewID("md")
					}
					err = s.Store.Update(func(d *store.Data) error { d.Mandates = store.Upsert(d.Mandates, v, store.MandateID); return nil })
					out = v
				}
			}
		case "deals":
			var v model.Deal
			if err = decode(r, &v); err == nil {
				if err = validIDs(v.ID, v.PlayerID); err != nil {
					break
				}
				if v.PlayerID == "" {
					err = errMissing
				} else {
					if v.ID == "" {
						v.ID = store.NewID("dl")
						v.CreatedAt = s.now()
					}
					if v.Stage == "" {
						v.Stage = "prospect"
					}
					err = s.Store.Update(func(d *store.Data) error {
						if old := store.Find(d.Deals, v.ID, store.DealID); old != nil && v.Offers == nil {
							v.Offers = old.Offers // offers are edited through their own endpoint
						}
						if v.Offers == nil {
							v.Offers = []model.Offer{}
						}
						d.Deals = store.Upsert(d.Deals, v, store.DealID)
						return nil
					})
					out = v
				}
			}
		}
		if err != nil {
			fail(w, 400, err)
			return
		}
		writeJSON(w, 200, out)
	}
}

func (s *Server) remove(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var ok bool
		s.Store.Update(func(d *store.Data) error {
			switch kind {
			case "players":
				d.Players, ok = store.Remove(d.Players, id, store.PlayerID)
			case "clubs":
				d.Clubs, ok = store.Remove(d.Clubs, id, store.ClubID)
			case "contacts":
				d.Contacts, ok = store.Remove(d.Contacts, id, store.ContactID)
			case "signals":
				d.Signals, ok = store.Remove(d.Signals, id, store.SignalID)
			case "mandates":
				d.Mandates, ok = store.Remove(d.Mandates, id, store.MandateID)
			case "deals":
				d.Deals, ok = store.Remove(d.Deals, id, store.DealID)
			}
			return nil
		})
		if !ok {
			fail(w, 404, store.ErrNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) upsertOffer(w http.ResponseWriter, r *http.Request) {
	var o model.Offer
	if err := decode(r, &o); err != nil {
		fail(w, 400, err)
		return
	}
	if o.ClubID == "" {
		fail(w, 400, errMissing)
		return
	}
	if err := validIDs(o.ID, o.ClubID); err != nil {
		fail(w, 400, err)
		return
	}
	if o.ID == "" {
		o.ID = store.NewID("of")
	}
	if o.Representing == "" {
		o.Representing = "player"
	}
	if o.ReceivedAt.IsZero() {
		o.ReceivedAt = model.Date{Time: s.now().UTC().Truncate(24 * time.Hour)}
	}
	err := s.Store.Update(func(d *store.Data) error {
		dl := store.Find(d.Deals, r.PathValue("id"), store.DealID)
		if dl == nil {
			return store.ErrNotFound
		}
		if old := store.Find(dl.Offers, o.ID, store.OfferID); old != nil && o.AIReview == "" {
			o.AIReview = old.AIReview
		}
		dl.Offers = store.Upsert(dl.Offers, o, store.OfferID)
		if dl.Stage == "prospect" || dl.Stage == "talks" {
			dl.Stage = "offer"
		}
		return nil
	})
	if err != nil {
		fail(w, 404, err)
		return
	}
	writeJSON(w, 200, o)
}

func (s *Server) removeOffer(w http.ResponseWriter, r *http.Request) {
	err := s.Store.Update(func(d *store.Data) error {
		dl := store.Find(d.Deals, r.PathValue("id"), store.DealID)
		if dl == nil {
			return store.ErrNotFound
		}
		var ok bool
		if dl.Offers, ok = store.Remove(dl.Offers, r.PathValue("oid"), store.OfferID); !ok {
			return store.ErrNotFound
		}
		return nil
	})
	if err != nil {
		fail(w, 404, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- AI endpoints ---

func (s *Server) aiCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 3*time.Minute)
}

func playerFacts(d store.Data, p *model.Player, now time.Time) string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("Player: %s, %s, age %d, %s, club %s, contract until %s, market value €%d, current wage €%d/yr, foot %s. Notes: %s",
		p.Name, p.Position, p.Age(now), p.Nationality, d.ClubName(p.ClubID), p.ContractUntil, p.MarketValueEUR, p.AnnualWageEUR, p.Foot, p.Notes)
}

func (s *Server) aiPitch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PlayerID string `json:"player_id"`
		ClubID   string `json:"club_id"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	db := s.build()
	var m *copilot.Match
	for i := range db.Matches {
		if db.Matches[i].PlayerID == req.PlayerID && db.Matches[i].ClubID == req.ClubID {
			m = &db.Matches[i]
			break
		}
	}
	if m == nil {
		fail(w, 404, errors.New("no current match for that player and club"))
		return
	}
	if !s.AI.Enabled() {
		writeJSON(w, 200, map[string]any{"text": copilot.TemplatePitch(db.Data, *m), "source": "template"})
		return
	}
	club := store.Find(db.Clubs, m.ClubID, store.ClubID)
	facts := fmt.Sprintf("%s\nClub: %s (%s, %s, budget %s). Why now: %s.\nClub contact: %s\nAgent: %s, %s",
		playerFacts(db.Data, db.PlayerByID(m.PlayerID), s.now()), club.Name, club.League, club.Country, club.BudgetTier,
		strings.Join(m.Reasons, "; "), m.Contact, db.Profile.Name, db.Profile.Agency)
	ctx, cancel := s.aiCtx(r)
	defer cancel()
	text, err := s.AI.Pitch(ctx, facts)
	if err != nil {
		fail(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]any{"text": text, "source": s.AI.Model()})
}

func (s *Server) aiBrief(w http.ResponseWriter, r *http.Request) {
	db := s.build()
	var b strings.Builder
	fmt.Fprintf(&b, "Today: %s\n\nCompliance alerts:\n", db.Today)
	for i, a := range db.Alerts {
		if i == 10 {
			break
		}
		fmt.Fprintf(&b, "- [%s] %s: %s %s\n", a.Level, a.Subject, a.Text, a.Due)
	}
	b.WriteString("\nTop player-club matches:\n")
	for i, m := range db.Matches {
		if i == 8 {
			break
		}
		fmt.Fprintf(&b, "- %s -> %s (%s, score %d). Reasons: %s. Contact: %s\n", m.Player, m.Club, m.Position, m.Score, strings.Join(m.Reasons, "; "), m.Contact)
	}
	b.WriteString("\nRecent club news:\n")
	for i, sg := range db.Signals {
		if i == 10 {
			break
		}
		fmt.Fprintf(&b, "- %s %s: %s\n", sg.Date, db.ClubName(sg.ClubID), sg.Summary)
	}
	b.WriteString("\nOpen deals:\n")
	for _, dv := range db.Deals {
		if dv.Stage == "signed" || dv.Stage == "lost" {
			continue
		}
		p := db.PlayerByID(dv.PlayerID)
		name := dv.PlayerID
		if p != nil {
			name = p.Name
		}
		fmt.Fprintf(&b, "- %s (%s, stage %s, %d offers)\n", name, dv.Type, dv.Stage, len(dv.Offers))
	}
	if !s.AI.Enabled() {
		writeJSON(w, 200, map[string]any{"text": b.String(), "source": "rules"})
		return
	}
	ctx, cancel := s.aiCtx(r)
	defer cancel()
	text, err := s.AI.Brief(ctx, b.String())
	if err != nil {
		fail(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]any{"text": text, "source": s.AI.Model()})
}

func (s *Server) aiReview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DealID  string `json:"deal_id"`
		OfferID string `json:"offer_id"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	if !s.AI.Enabled() {
		fail(w, 400, ai.ErrDisabled)
		return
	}
	d := s.Store.Snapshot()
	dl := store.Find(d.Deals, req.DealID, store.DealID)
	if dl == nil {
		fail(w, 404, store.ErrNotFound)
		return
	}
	o := store.Find(dl.Offers, req.OfferID, store.OfferID)
	if o == nil {
		fail(w, 404, store.ErrNotFound)
		return
	}
	p := d.PlayerByID(dl.PlayerID)
	a := deals.Analyze(p, *o, s.Caps)
	offerJSON, _ := json.MarshalIndent(o, "", " ")
	analysisJSON, _ := json.MarshalIndent(a, "", " ")
	others := []string{}
	for _, x := range dl.Offers {
		if x.ID != o.ID {
			others = append(others, fmt.Sprintf("%s: fee €%d, wage €%d/yr x %.1f yrs, signing €%d", d.ClubName(x.ClubID), x.TransferFeeEUR, x.AnnualWageEUR, x.Years, x.SigningBonusEUR))
		}
	}
	facts := fmt.Sprintf("%s\nDeal type: %s. Offering club: %s.\nOffer (euros):\n%s\nRule-based analysis:\n%s\nCompeting offers: %s",
		playerFacts(d, p, s.now()), dl.Type, d.ClubName(o.ClubID), offerJSON, analysisJSON, strings.Join(others, " | "))
	ctx, cancel := s.aiCtx(r)
	defer cancel()
	text, err := s.AI.ReviewOffer(ctx, facts)
	if err != nil {
		fail(w, 502, err)
		return
	}
	s.Store.Update(func(d *store.Data) error {
		if dl := store.Find(d.Deals, req.DealID, store.DealID); dl != nil {
			if o := store.Find(dl.Offers, req.OfferID, store.OfferID); o != nil {
				o.AIReview = text
			}
		}
		return nil
	})
	writeJSON(w, 200, map[string]any{"text": text, "source": s.AI.Model()})
}

func (s *Server) aiSignals(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil || strings.TrimSpace(req.Text) == "" {
		fail(w, 400, errors.New("paste some news text"))
		return
	}
	if !s.AI.Enabled() {
		fail(w, 400, ai.ErrDisabled)
		return
	}
	d := s.Store.Snapshot()
	names := make([]string, len(d.Clubs))
	for i, c := range d.Clubs {
		names[i] = c.Name
	}
	ctx, cancel := s.aiCtx(r)
	defer cancel()
	found, err := s.AI.ExtractSignals(ctx, req.Text, names)
	if err != nil {
		fail(w, 502, err)
		return
	}
	var added []model.Signal
	err = s.Store.Update(func(d *store.Data) error {
		for _, f := range found {
			var clubID string
			for _, c := range d.Clubs {
				if strings.EqualFold(c.Name, f.Club) {
					clubID = c.ID
				}
			}
			if clubID == "" && f.Club != "" {
				c := model.Club{ID: store.NewID("cl"), Name: f.Club}
				d.Clubs = append(d.Clubs, c)
				clubID = c.ID
			}
			if clubID == "" {
				continue
			}
			sg := model.Signal{ID: store.NewID("sg"), ClubID: clubID, Kind: f.Kind, Position: f.Position, Summary: f.Summary,
				Date: model.Date{Time: s.now().UTC().Truncate(24 * time.Hour)}, Source: "pasted news (AI)"}
			d.Signals = append(d.Signals, sg)
			added = append(added, sg)
		}
		return nil
	})
	if err != nil {
		log.Print(err)
	}
	writeJSON(w, 200, map[string]any{"added": added})
}
