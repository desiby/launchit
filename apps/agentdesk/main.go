// agentdesk is an AI workspace for football agents: players, clubs and
// contacts, a transfer-window copilot, a deal room and compliance autopilot.
// It runs as a launchit app (see README.md).
package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/launchit/launchit/apps/agentdesk/ai"
	"github.com/launchit/launchit/apps/agentdesk/deals"
	"github.com/launchit/launchit/apps/agentdesk/seed"
	"github.com/launchit/launchit/apps/agentdesk/store"
	"github.com/launchit/launchit/apps/agentdesk/web"
)

func main() {
	port := env("PORT", "8080")
	dataDir := env("DATA_DIR", "/data")
	path := filepath.Join(dataDir, "agentdesk.json")
	if os.Getenv("AGENTDESK_MEMORY") == "1" {
		path = ""
	}
	st, err := store.Open(path)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	if st.Empty() && os.Getenv("AGENTDESK_SEED") != "0" {
		demo := seed.Demo(time.Now())
		if err := st.Update(func(d *store.Data) error { *d = demo; return nil }); err != nil {
			log.Fatalf("seed: %v", err)
		}
		log.Print("empty store: loaded fictional demo data (set AGENTDESK_SEED=0 to skip)")
	}

	caps := deals.DefaultCaps
	if v, err := strconv.ParseInt(os.Getenv("FEE_CAP_THRESHOLD_EUR"), 10, 64); err == nil && v > 0 {
		caps.ThresholdEUR = v
	}
	caps.Enforced = os.Getenv("FEE_CAPS_ENFORCED") == "1"

	aic := ai.New()
	if aic.Enabled() {
		log.Printf("AI enabled with %s", aic.Model())
	} else {
		log.Print("AI disabled: set ANTHROPIC_API_KEY to enable pitches, briefs and offer reviews")
	}

	srv := &web.Server{Store: st, AI: aic, Caps: caps, Password: os.Getenv("AGENTDESK_PASSWORD")}
	if srv.Password == "" {
		log.Print("warning: AGENTDESK_PASSWORD is not set, the workspace is open to anyone who can reach it")
	}
	log.Printf("agentdesk listening on :%s (data %s)", port, nonEmpty(path, "in memory"))
	log.Fatal((&http.Server{Addr: ":" + port, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
