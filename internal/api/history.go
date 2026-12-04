package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/store"
)

// parseSince accepts a duration back from now ("90s", "15m", "6h", "2d")
// or an RFC 3339 timestamp.
func parseSince(s string, def time.Duration) (time.Time, error) {
	if s == "" {
		return time.Now().Add(-def), nil
	}
	if strings.HasSuffix(s, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil {
			return time.Now().Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q (use e.g. 30m, 6h, 2d or an RFC 3339 timestamp)", s)
}

type agentLogBatch struct {
	Node  string          `json:"node"`
	Lines []store.LogLine `json:"lines"`
}

func (s *Server) agentLogs(w http.ResponseWriter, r *http.Request) {
	var in agentLogBatch
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	for i := range in.Lines {
		in.Lines[i].Node = in.Node
	}
	n, err := s.Store.InsertLogs(r.Context(), in.Lines)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]int64{"stored": n})
}

func (s *Server) agentLogCursor(w http.ResponseWriter, r *http.Request) {
	cur, err := s.Store.LogCursor(r.Context(), r.URL.Query().Get("node"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, cur)
}

// historyLogs serves stored logs (used by appLogs when since/until/grep is set).
func (s *Server) historyLogs(w http.ResponseWriter, r *http.Request, a *store.App) {
	q := r.URL.Query()
	since, err := parseSince(q.Get("since"), time.Hour)
	if err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	var until time.Time
	if q.Get("until") != "" {
		if until, err = parseSince(q.Get("until"), 0); err != nil {
			errJSON(w, 400, "%v", err)
			return
		}
	}
	limit, _ := strconv.Atoi(q.Get("tail"))
	if q.Get("tail") == "" || q.Get("tail") == "all" {
		limit = 5000
	}
	lines, err := s.Store.QueryLogs(r.Context(), store.LogQuery{AppID: a.ID, Since: since, Until: until, Grep: q.Get("grep"), Limit: limit})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	ts := q.Get("timestamps") == "true"
	for _, l := range lines {
		prefix := fmt.Sprintf("[%s.%d@%s v%d] ", a.Name, l.Slot, l.Node, l.Release)
		if ts {
			prefix += l.At.UTC().Format(time.RFC3339Nano) + " "
		}
		io.WriteString(w, prefix+l.Line+"\n")
	}
}

func (s *Server) appMetrics(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	since, err := parseSince(r.URL.Query().Get("since"), 6*time.Hour)
	if err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	pts, err := s.Store.AppMetrics(r.Context(), a.ID, since, 240)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if pts == nil {
		pts = []store.MetricPoint{}
	}
	writeJSON(w, 200, map[string]any{"app": a.Name, "since": since, "points": pts})
}

// ---- shared ACME cache for ingress nodes (autocert.Cache over HTTP) ----

func certKey(r *http.Request) (string, bool) {
	k := r.URL.Query().Get("key")
	return k, k != "" && len(k) < 512
}

func (s *Server) agentGetCert(w http.ResponseWriter, r *http.Request) {
	k, ok := certKey(r)
	if !ok {
		errJSON(w, 400, "key required")
		return
	}
	b, err := s.Store.GetCert(r.Context(), k)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(b)
}

func (s *Server) agentPutCert(w http.ResponseWriter, r *http.Request) {
	k, ok := certKey(r)
	if !ok {
		errJSON(w, 400, "key required")
		return
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if err := s.Store.PutCert(r.Context(), k, b); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) agentDeleteCert(w http.ResponseWriter, r *http.Request) {
	k, ok := certKey(r)
	if !ok {
		errJSON(w, 400, "key required")
		return
	}
	if err := s.Store.DeleteCert(r.Context(), k); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(204)
}
