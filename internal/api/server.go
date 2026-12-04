// Package api is the control plane's HTTP API: the REST interface used by
// the CLI and dashboard, the agent protocol, git webhooks, the Traefik HTTP
// provider, Prometheus metrics and the server-sent event stream.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/dashboard"
	"github.com/launchit/launchit/internal/docker"
	"github.com/launchit/launchit/internal/natsx"
	"github.com/launchit/launchit/internal/objstore"
	"github.com/launchit/launchit/internal/reconciler"
	"github.com/launchit/launchit/internal/store"
	"github.com/launchit/launchit/internal/version"
)

// Config wires the API server.
type Config struct {
	Store      *store.Store
	Bus        *reconciler.Bus
	Reconciler *reconciler.Reconciler
	Elector    *reconciler.Elector
	NC         *natsx.Conn
	Docker     *docker.Client // used for image builds; may be nil
	Log        *slog.Logger

	JoinToken     string // shared secret agents use to register
	NatsURL       string // advertised to agents (token is added)
	DataDir       string // snapshots live in DataDir/snapshots
	Registry      string // optional registry to push built images to
	ContainerNet  string // e.g. "10.210" -> node n gets 10.210.n.0/24
	MeshNet       string // e.g. "10.211" -> node n gets 10.211.0.n
	DNSDomain     string // "internal"
	ACMEResolver  string // Traefik cert resolver name for TLS ("" = HTTP only)
	PublicMetrics bool
	// Snapshot archive backends by name ("local" always, "s3" when
	// configured); new snapshots go to SnapshotStore.
	SnapshotStores map[string]objstore.Store
	SnapshotStore  string
	// ProjectIsolation blocks container traffic between projects.
	ProjectIsolation bool
}

type Server struct {
	Config
	mux    *http.ServeMux
	agents *http.Client
}

func New(cfg Config) *Server {
	s := &Server{Config: cfg, mux: http.NewServeMux(), agents: &http.Client{Timeout: 0}}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w, code: 200}
	defer func() {
		if rec := recover(); rec != nil {
			s.Log.Error("panic in handler", "path", r.URL.Path, "panic", rec)
			http.Error(sw, "internal error", 500)
		}
		if !strings.HasPrefix(r.URL.Path, "/v1/agent/") && r.URL.Path != "/healthz" {
			s.Log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", sw.code, "dur", time.Since(start))
		}
	}()
	s.mux.ServeHTTP(sw, r)
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) routes() {
	m := s.mux
	// public
	m.HandleFunc("GET /healthz", s.healthz)
	m.HandleFunc("GET /v1/version", s.versionInfo)
	m.Handle("GET /", dashboard.Handler())
	m.HandleFunc("POST /v1/hooks/git/{appID}", s.gitWebhook)
	m.HandleFunc("GET /metrics", s.metrics)

	// user API
	u := func(p string, h func(http.ResponseWriter, *http.Request, *store.User)) { m.HandleFunc(p, s.user(h)) }
	u("GET /v1/me", s.me)
	u("POST /v1/tokens", s.createToken)
	u("GET /v1/users", s.listUsers)
	u("POST /v1/users", s.createUser)
	u("GET /v1/projects", s.listProjects)
	u("POST /v1/projects", s.createProject)
	u("DELETE /v1/projects/{project}", s.deleteProject)
	u("GET /v1/projects/{project}/usage", s.projectUsage)
	u("PUT /v1/projects/{project}/quotas", s.setQuotas)
	u("GET /v1/projects/{project}/members", s.listMembers)
	u("PUT /v1/projects/{project}/members", s.setMember)
	u("DELETE /v1/projects/{project}/members/{email}", s.removeMember)

	u("GET /v1/projects/{project}/apps", s.listApps)
	u("POST /v1/projects/{project}/apps", s.createApp)
	u("GET /v1/projects/{project}/apps/{app}", s.getApp)
	u("PATCH /v1/projects/{project}/apps/{app}", s.patchApp)
	u("DELETE /v1/projects/{project}/apps/{app}", s.deleteApp)
	u("POST /v1/projects/{project}/apps/{app}/deploy", s.deployApp)
	u("POST /v1/projects/{project}/apps/{app}/scale", s.scaleApp)
	u("POST /v1/projects/{project}/apps/{app}/restart", s.restartApp)
	u("GET /v1/projects/{project}/apps/{app}/releases", s.listReleases)
	u("POST /v1/projects/{project}/apps/{app}/rollback", s.rollbackApp)
	u("GET /v1/projects/{project}/apps/{app}/containers", s.appContainers)
	u("GET /v1/projects/{project}/apps/{app}/logs", s.appLogs)
	u("GET /v1/projects/{project}/apps/{app}/stats", s.appStats)
	u("GET /v1/projects/{project}/apps/{app}/metrics", s.appMetrics)
	u("POST /v1/projects/{project}/apps/{app}/builds", s.uploadBuild)
	u("GET /v1/projects/{project}/apps/{app}/builds", s.listBuilds)
	u("GET /v1/projects/{project}/apps/{app}/builds/{build}", s.getBuild)
	u("POST /v1/projects/{project}/apps/{app}/git", s.gitDeploy)
	u("GET /v1/projects/{project}/apps/{app}/previews", s.listPreviews)

	u("GET /v1/projects/{project}/volumes", s.listVolumes)
	u("POST /v1/projects/{project}/volumes", s.createVolume)
	u("DELETE /v1/projects/{project}/volumes/{volume}", s.deleteVolume)
	u("GET /v1/projects/{project}/volumes/{volume}/snapshots", s.listSnapshots)
	u("POST /v1/projects/{project}/volumes/{volume}/snapshots", s.createSnapshot)
	u("POST /v1/projects/{project}/volumes/{volume}/snapshots/{snapshot}/restore", s.restoreSnapshot)
	u("DELETE /v1/projects/{project}/volumes/{volume}/snapshots/{snapshot}", s.deleteSnapshot)

	u("GET /v1/templates", s.listTemplates)
	u("POST /v1/projects/{project}/templates/{template}", s.instantiateTemplate)

	u("GET /v1/nodes", s.listNodes)
	u("GET /v1/nodes/{node}", s.getNode)
	u("POST /v1/nodes/{node}/drain", s.drainNode)
	u("POST /v1/nodes/{node}/activate", s.activateNode)
	u("DELETE /v1/nodes/{node}", s.deleteNode)
	u("GET /v1/cluster", s.clusterInfo)
	u("GET /v1/containers", s.allContainers)

	u("GET /v1/events", s.listEvents)
	u("GET /v1/events/stream", s.streamEvents)
	u("GET /v1/admin/backup", s.backup)
	u("POST /v1/admin/restore", s.restore)

	// agent protocol (join token)
	a := func(p string, h http.HandlerFunc) { m.HandleFunc(p, s.agent(h)) }
	a("POST /v1/agent/register", s.agentRegister)
	a("POST /v1/agent/heartbeat", s.agentHeartbeat)
	a("GET /v1/agent/assignments", s.agentAssignments)
	a("POST /v1/agent/logs", s.agentLogs)
	a("GET /v1/agent/logs/cursor", s.agentLogCursor)
	a("GET /v1/agent/peers", s.agentPeers)
	a("GET /v1/agent/dns", s.agentDNS)
	a("GET /v1/agent/netpolicy", s.agentNetPolicy)
	a("GET /v1/agent/certs", s.agentGetCert)
	a("PUT /v1/agent/certs", s.agentPutCert)
	a("DELETE /v1/agent/certs", s.agentDeleteCert)
	a("GET /v1/agent/endpoints", s.agentEndpoints)
	a("PUT /v1/agent/snapshots/{snapshot}", s.agentPutSnapshot)
	a("GET /v1/agent/snapshots/{snapshot}", s.agentGetSnapshot)
	a("GET /v1/agent/images", s.agentImage)
	a("GET /v1/traefik", s.traefikConfig)
}

// ---- helpers -------------------------------------------------------------------

type ctxKey int

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func errJSON(w http.ResponseWriter, code int, format string, args ...any) {
	writeJSON(w, code, map[string]string{"error": fmt.Sprintf(format, args...)})
}

// storeErr maps store errors to HTTP responses.
func (s *Server) storeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		errJSON(w, 404, "not found")
	case isUnique(err):
		errJSON(w, 409, "already exists")
	default:
		s.Log.Error("store error", "err", err)
		errJSON(w, 500, "internal error: %v", err)
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && err != io.EOF {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,38}[a-z0-9]$|^[a-z]$`)

func validName(n string) bool { return nameRe.MatchString(n) }

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if t := r.URL.Query().Get("token"); t != "" { // for EventSource / browser downloads
		return t
	}
	return ""
}

func (s *Server) user(h func(http.ResponseWriter, *http.Request, *store.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			errJSON(w, 401, "missing bearer token")
			return
		}
		u, err := s.Store.UserByToken(r.Context(), tok)
		if err != nil {
			errJSON(w, 401, "invalid token")
			return
		}
		h(w, r, u)
	}
}

func (s *Server) agent(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.JoinToken)) != 1 {
			errJSON(w, 401, "invalid join token")
			return
		}
		h(w, r)
	}
}

var roleRank = map[string]int{"viewer": 1, "member": 2, "owner": 3, "admin": 4}

// project loads {project} from the path and checks the caller has at least
// minRole. It writes the error response and returns nil on failure.
func (s *Server) project(w http.ResponseWriter, r *http.Request, u *store.User, minRole string) *store.Project {
	p, err := s.Store.ProjectByName(r.Context(), r.PathValue("project"))
	if err != nil {
		s.storeErr(w, err)
		return nil
	}
	if u.IsAdmin {
		p.Role = "admin"
		return p
	}
	role, err := s.Store.Role(r.Context(), p.ID, u.ID)
	if err != nil {
		s.storeErr(w, err)
		return nil
	}
	if role == "" {
		errJSON(w, 404, "not found")
		return nil
	}
	if roleRank[role] < roleRank[minRole] {
		errJSON(w, 403, "requires %s role (you are %s)", minRole, role)
		return nil
	}
	p.Role = role
	return p
}

func (s *Server) app(w http.ResponseWriter, r *http.Request, u *store.User, minRole string) (*store.Project, *store.App) {
	p := s.project(w, r, u, minRole)
	if p == nil {
		return nil, nil
	}
	a, err := s.Store.GetApp(r.Context(), p.ID, r.PathValue("app"))
	if err != nil {
		s.storeErr(w, err)
		return nil, nil
	}
	return p, a
}

func requireAdmin(w http.ResponseWriter, u *store.User) bool {
	if !u.IsAdmin {
		errJSON(w, 403, "admin only")
		return false
	}
	return true
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "23505")
}

// ---- misc handlers ------------------------------------------------------------------

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if _, err := s.Store.SchemaVersion(ctx); err != nil {
		errJSON(w, 503, "database: %v", err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "leader": s.Elector != nil && s.Elector.IsLeader()})
}

func (s *Server) versionInfo(w http.ResponseWriter, r *http.Request) {
	sv, _ := s.Store.SchemaVersion(r.Context())
	writeJSON(w, 200, map[string]any{"version": version.Version, "schema": sv, "leader": s.Elector != nil && s.Elector.IsLeader()})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, u)
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, u *store.User) {
	var in struct{ Name string }
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	tok, err := s.Store.CreateToken(r.Context(), u.ID, in.Name)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 201, map[string]string{"token": tok})
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	users, err := s.Store.ListUsers(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, users)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	var in struct {
		Email, Name string
		Admin       bool
	}
	if err := decode(r, &in); err != nil || !strings.Contains(in.Email, "@") {
		errJSON(w, 400, "email required")
		return
	}
	nu, err := s.Store.CreateUser(r.Context(), in.Email, in.Name, in.Admin)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	tok, err := s.Store.CreateToken(r.Context(), nu.ID, "initial")
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "user.created", "", nu.Email, "user "+nu.Email+" created by "+u.Email, nil)
	writeJSON(w, 201, map[string]any{"user": nu, "token": tok})
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request, u *store.User) {
	ps, err := s.Store.ListProjects(r.Context(), u)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if ps == nil {
		ps = []store.Project{}
	}
	writeJSON(w, 200, ps)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	var in struct{ Name string }
	if err := decode(r, &in); err != nil || !validName(in.Name) {
		errJSON(w, 400, "name must be lowercase letters, digits and dashes")
		return
	}
	p, err := s.Store.CreateProject(r.Context(), in.Name, u.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "project.created", p.ID, p.Name, "project "+p.Name+" created", nil)
	writeJSON(w, 201, p)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "owner")
	if p == nil {
		return
	}
	apps, _ := s.Store.ListApps(r.Context(), p.ID)
	if len(apps) > 0 && r.URL.Query().Get("force") != "true" {
		errJSON(w, 409, "project has %d apps; delete them first or pass force=true", len(apps))
		return
	}
	// Mark containers for removal first so agents clean up, then cascade.
	for _, a := range apps {
		s.Store.SetReplicas(r.Context(), a.ID, 0)
	}
	if len(apps) > 0 {
		s.Reconciler.Kick()
		time.Sleep(100 * time.Millisecond)
	}
	if err := s.Store.DeleteProject(r.Context(), p.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "project.deleted", "", p.Name, "project "+p.Name+" deleted", nil)
	w.WriteHeader(204)
}

func (s *Server) projectUsage(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "viewer")
	if p == nil {
		return
	}
	us, err := s.Store.ProjectUsage(r.Context(), p.ID, "")
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"usage": us, "quotas": map[string]int{
		"max_apps": p.QuotaMaxApps, "max_containers": p.QuotaMaxContainers, "max_memory_mb": p.QuotaMaxMemoryMB}})
}

func (s *Server) setQuotas(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	p := s.project(w, r, u, "owner")
	if p == nil {
		return
	}
	var in struct {
		MaxApps       int `json:"max_apps"`
		MaxContainers int `json:"max_containers"`
		MaxMemoryMB   int `json:"max_memory_mb"`
	}
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if err := s.Store.SetQuotas(r.Context(), p.ID, in.MaxApps, in.MaxContainers, in.MaxMemoryMB); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "project.quotas", p.ID, p.Name, fmt.Sprintf("quotas for %s set to apps=%d containers=%d memory=%dMB", p.Name, in.MaxApps, in.MaxContainers, in.MaxMemoryMB), nil)
	writeJSON(w, 200, in)
}

// checkQuota verifies a prospective app config fits the project's quotas.
func (s *Server) checkQuota(ctx context.Context, p *store.Project, excludeAppID string, newApp bool, replicas, memMB int) error {
	us, err := s.Store.ProjectUsage(ctx, p.ID, excludeAppID)
	if err != nil {
		return err
	}
	if newApp && p.QuotaMaxApps > 0 && us.Apps+1 > p.QuotaMaxApps {
		return fmt.Errorf("quota exceeded: project allows %d apps", p.QuotaMaxApps)
	}
	if p.QuotaMaxContainers > 0 && us.Containers+replicas > p.QuotaMaxContainers {
		return fmt.Errorf("quota exceeded: project allows %d containers (%d in use elsewhere)", p.QuotaMaxContainers, us.Containers)
	}
	if p.QuotaMaxMemoryMB > 0 && us.MemoryMB+replicas*memMB > p.QuotaMaxMemoryMB {
		return fmt.Errorf("quota exceeded: project allows %dMB memory (%dMB in use elsewhere)", p.QuotaMaxMemoryMB, us.MemoryMB)
	}
	return nil
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "viewer")
	if p == nil {
		return
	}
	ms, err := s.Store.ListMembers(r.Context(), p.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, ms)
}

func (s *Server) setMember(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "owner")
	if p == nil {
		return
	}
	var in struct{ Email, Role string }
	if err := decode(r, &in); err != nil || roleRank[in.Role] == 0 || in.Role == "admin" {
		errJSON(w, 400, "role must be owner, member or viewer")
		return
	}
	mu, err := s.Store.UserByEmail(r.Context(), in.Email)
	if err != nil {
		errJSON(w, 404, "no user with email %s (an admin can create one)", in.Email)
		return
	}
	if err := s.Store.SetMember(r.Context(), p.ID, mu.ID, in.Role); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "project.member", p.ID, mu.Email, fmt.Sprintf("%s is now %s of %s", mu.Email, in.Role, p.Name), nil)
	writeJSON(w, 200, store.Member{UserID: mu.ID, Email: mu.Email, Role: in.Role})
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "owner")
	if p == nil {
		return
	}
	mu, err := s.Store.UserByEmail(r.Context(), r.PathValue("email"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.Store.RemoveMember(r.Context(), p.ID, mu.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request, u *store.User) {
	var ids []string
	all := u.IsAdmin
	if pn := r.URL.Query().Get("project"); pn != "" {
		r.SetPathValue("project", pn)
		p := s.project(w, r, u, "viewer")
		if p == nil {
			return
		}
		ids, all = []string{p.ID}, false
	} else if !u.IsAdmin {
		ps, _ := s.Store.ListProjects(r.Context(), u)
		for _, p := range ps {
			ids = append(ids, p.ID)
		}
	}
	evs, err := s.Store.ListEvents(r.Context(), ids, all, 200)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if evs == nil {
		evs = []store.Event{}
	}
	writeJSON(w, 200, evs)
}

// streamEvents relays bus events as server-sent events.
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, u *store.User) {
	if s.NC == nil {
		errJSON(w, 503, "event bus unavailable")
		return
	}
	allowed := map[string]bool{}
	if !u.IsAdmin {
		ps, _ := s.Store.ListProjects(r.Context(), u)
		for _, p := range ps {
			allowed[p.ID] = true
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	ch := make(chan []byte, 64)
	sub, _ := s.NC.Subscribe(">", func(m *natsx.Msg) {
		if strings.HasPrefix(m.Subject, "node.") && strings.HasSuffix(m.Subject, ".sync") || m.Subject == "reconcile" {
			return
		}
		var e store.Event
		if json.Unmarshal(m.Data, &e) != nil || e.Kind == "" {
			return
		}
		if !u.IsAdmin && (e.ProjectID == nil || !allowed[*e.ProjectID]) {
			return
		}
		select {
		case ch <- m.Data:
		default:
		}
	})
	defer sub.Unsubscribe()
	fmt.Fprint(w, ": connected\n\n")
	if fl != nil {
		fl.Flush()
	}
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", b)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		if fl != nil {
			fl.Flush()
		}
	}
}

func (s *Server) backup(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	b, err := s.Store.Backup(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="launchit-backup-%s.json"`, time.Now().UTC().Format("20060102-150405")))
	writeJSON(w, 200, b)
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	var data map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<30)).Decode(&data); err != nil {
		errJSON(w, 400, "invalid backup: %v", err)
		return
	}
	if err := s.Store.Restore(r.Context(), data); err != nil {
		errJSON(w, 400, "restore failed: %v", err)
		return
	}
	s.Bus.Emit(r.Context(), "cluster.restored", "", "", "control-plane state restored from backup by "+u.Email, nil)
	s.Reconciler.Kick()
	writeJSON(w, 200, map[string]bool{"ok": true})
}
