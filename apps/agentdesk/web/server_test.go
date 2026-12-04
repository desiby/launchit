package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/ai"
	"github.com/launchit/launchit/apps/agentdesk/deals"
	"github.com/launchit/launchit/apps/agentdesk/seed"
	"github.com/launchit/launchit/apps/agentdesk/store"
)

func newServer(t *testing.T, pw string) (*Server, http.Handler, string) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	path := filepath.Join(t.TempDir(), "db.json")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	demo := seed.Demo(now)
	st.Update(func(d *store.Data) error { *d = demo; return nil })
	s := &Server{Store: st, AI: ai.New(), Caps: deals.DefaultCaps, Password: pw, Now: func() time.Time { return now }}
	return s, s.Handler(), path
}

func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	var b bytes.Buffer
	if body != nil {
		json.NewEncoder(&b).Encode(body)
	}
	r := httptest.NewRequest(method, path, &b)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestDashboard(t *testing.T) {
	_, h, _ := newServer(t, "")
	w := do(t, h, "GET", "/api/dashboard", nil)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var d Dashboard
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Players) == 0 || len(d.Alerts) == 0 || len(d.Matches) == 0 || len(d.Deals[0].Analyses) != 2 {
		t.Fatalf("dashboard incomplete: %d players, %d alerts, %d matches", len(d.Players), len(d.Alerts), len(d.Matches))
	}
	if d.AIEnabled {
		t.Fatal("AI should be off without a key")
	}
	if w := do(t, h, "GET", "/", nil); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("agentdesk")) {
		t.Fatalf("ui: %d", w.Code)
	}
}

func TestCRUDAndPersistence(t *testing.T) {
	_, h, path := newServer(t, "")
	w := do(t, h, "POST", "/api/players", map[string]any{"name": "New Kid", "position": "ST", "market_value_eur": 100000})
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var p struct{ ID string }
	json.Unmarshal(w.Body.Bytes(), &p)
	if w := do(t, h, "POST", "/api/players", map[string]any{"id": p.ID, "name": "New Kid", "position": "ST", "market_value_eur": 250000}); w.Code != 200 {
		t.Fatalf("update: %d", w.Code)
	}
	st, _ := store.Open(path)
	got := st.Snapshot().PlayerByID(p.ID)
	if got == nil || len(got.ValueHistory) != 2 {
		t.Fatalf("value history not tracked/persisted: %+v", got)
	}
	if w := do(t, h, "POST", "/api/players", map[string]any{"id": `x' onclick='alert(1)`, "name": "Bad"}); w.Code != 400 {
		t.Fatalf("bad id accepted: %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/deals/dl_okafor/offers", map[string]any{"club_id": "cl_aurelia", "annual_wage_eur": 900000, "years": 4, "agent_fee_pct": 3}); w.Code != 200 {
		t.Fatalf("offer: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, "DELETE", "/api/players/"+p.ID, nil); w.Code != 204 {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := do(t, h, "DELETE", "/api/players/"+p.ID, nil); w.Code != 404 {
		t.Fatalf("second delete: %d", w.Code)
	}
}

func TestAIFallbacks(t *testing.T) {
	_, h, _ := newServer(t, "")
	w := do(t, h, "POST", "/api/ai/brief", nil)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"rules"`)) {
		t.Fatalf("brief fallback: %d %s", w.Code, w.Body)
	}
	w = do(t, h, "POST", "/api/ai/pitch", map[string]string{"player_id": "pl_okafor", "club_id": "cl_rivergate"})
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"template"`)) {
		t.Fatalf("pitch fallback: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, "POST", "/api/ai/review", map[string]string{"deal_id": "dl_okafor", "offer_id": "of_1"}); w.Code != 400 {
		t.Fatalf("review without key: %d", w.Code)
	}
}

func TestPassword(t *testing.T) {
	_, h, _ := newServer(t, "s3cret")
	if w := do(t, h, "GET", "/api/dashboard", nil); w.Code != 401 {
		t.Fatalf("no auth: %d", w.Code)
	}
	if w := do(t, h, "GET", "/healthz", nil); w.Code != 200 {
		t.Fatalf("healthz must stay open: %d", w.Code)
	}
	r := httptest.NewRequest("GET", "/api/dashboard", nil)
	r.SetBasicAuth("agent", "s3cret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("with auth: %d", w.Code)
	}
}
