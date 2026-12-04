package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/launchit/launchit/internal/store"
	"github.com/launchit/launchit/internal/templates"
)

// kick asks the leader (possibly another replica) to reconcile now.
func (s *Server) kick() {
	s.Reconciler.Kick()
	s.Bus.Hint("reconcile")
}

type appInput struct {
	Name       string               `json:"name"`
	Image      *string              `json:"image"`
	Cmd        *[]string            `json:"cmd"`
	Env        map[string]*string   `json:"env"` // in PATCH, null removes a key
	Port       *int                 `json:"port"`
	Replicas   *int                 `json:"replicas"`
	CPUMillis  *int                 `json:"cpu_millis"`
	MemoryMB   *int                 `json:"memory_mb"`
	Domains    *[]string            `json:"domains"`
	HealthPath *string              `json:"health_path"`
	Volumes    *[]store.VolumeMount `json:"volumes"`
	Placement  *map[string]string   `json:"placement"`
	Strategy   *string              `json:"strategy"`
	GitRepo    *string              `json:"git_repo"`
	GitBranch  *string              `json:"git_branch"`
	Previews   *bool                `json:"previews"`
	NoDeploy   bool                 `json:"no_deploy"`
}

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z0-9-]{2,}$|^[a-z0-9-]+\.localhost$`)

// apply merges input into app and reports whether the runtime spec changed.
func (in *appInput) apply(a *store.App) (specChanged bool, err error) {
	before := a.AppSpec
	before.Env = map[string]string{}
	for k, v := range a.Env {
		before.Env[k] = v
	}
	if in.Image != nil {
		a.Image = strings.TrimSpace(*in.Image)
	}
	if in.Cmd != nil {
		a.Cmd = *in.Cmd
	}
	if in.Env != nil {
		if a.Env == nil {
			a.Env = map[string]string{}
		}
		for k, v := range in.Env {
			if v == nil {
				delete(a.Env, k)
			} else {
				a.Env[k] = *v
			}
		}
	}
	if in.Port != nil {
		if *in.Port < 0 || *in.Port > 65535 {
			return false, fmt.Errorf("invalid port")
		}
		a.Port = *in.Port
	}
	if in.Replicas != nil {
		if *in.Replicas < 0 || *in.Replicas > 100 {
			return false, fmt.Errorf("replicas must be 0-100")
		}
		a.Replicas = *in.Replicas
	}
	if in.CPUMillis != nil {
		a.CPUMillis = *in.CPUMillis
	}
	if in.MemoryMB != nil {
		if *in.MemoryMB < 0 {
			return false, fmt.Errorf("invalid memory")
		}
		a.MemoryMB = *in.MemoryMB
	}
	if in.Domains != nil {
		for i, d := range *in.Domains {
			d = strings.ToLower(strings.TrimSpace(d))
			if !domainRe.MatchString(d) {
				return false, fmt.Errorf("invalid domain %q", d)
			}
			(*in.Domains)[i] = d
		}
		a.Domains = *in.Domains
	}
	if in.HealthPath != nil {
		if *in.HealthPath != "" && !strings.HasPrefix(*in.HealthPath, "/") {
			return false, fmt.Errorf("health_path must start with /")
		}
		a.HealthPath = *in.HealthPath
	}
	if in.Volumes != nil {
		for _, v := range *in.Volumes {
			if !validName(v.Volume) || !strings.HasPrefix(v.Path, "/") {
				return false, fmt.Errorf("volume mounts need a valid volume name and absolute path")
			}
		}
		a.Volumes = *in.Volumes
	}
	if in.Placement != nil {
		a.Placement = *in.Placement
	}
	if in.Strategy != nil {
		if *in.Strategy != "rolling" && *in.Strategy != "recreate" {
			return false, fmt.Errorf("strategy must be rolling or recreate")
		}
		a.Strategy = *in.Strategy
	}
	if in.GitRepo != nil {
		a.GitRepo = *in.GitRepo
	}
	if in.GitBranch != nil {
		a.GitBranch = *in.GitBranch
	}
	if in.Previews != nil {
		a.Previews = *in.Previews
	}
	return !reflect.DeepEqual(before, a.AppSpec), nil
}

// ensureVolumes creates any project volumes an app mounts but that don't
// exist yet (local driver).
func (s *Server) ensureVolumes(ctx context.Context, p *store.Project, a *store.App) error {
	for _, m := range a.Volumes {
		if _, err := s.Store.GetVolume(ctx, p.ID, m.Volume); err == nil {
			continue
		}
		v := &store.Volume{ProjectID: p.ID, Name: m.Volume, Driver: "local"}
		if err := s.Store.CreateVolume(ctx, v, p.Name); err != nil && !isUnique(err) {
			return err
		}
		s.Bus.Emit(ctx, "volume.created", p.ID, v.Name, "volume "+v.Name+" created for "+a.Name, nil)
	}
	return nil
}

func (s *Server) listApps(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "viewer")
	if p == nil {
		return
	}
	apps, err := s.Store.ListApps(r.Context(), p.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if apps == nil {
		apps = []store.App{}
	}
	for i := range apps {
		if roleRank[p.Role] < roleRank["member"] {
			apps[i].WebhookSecret = ""
		}
	}
	writeJSON(w, 200, apps)
}

func (s *Server) createApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	var in appInput
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if !validName(in.Name) {
		errJSON(w, 400, "name must be lowercase letters, digits and dashes (max 40)")
		return
	}
	a := &store.App{ProjectID: p.ID, Project: p.Name, Name: in.Name, Replicas: 1, Strategy: "rolling"}
	a.MemoryMB = 256
	if _, err := in.apply(a); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	s.finishCreate(w, r, p, a, !in.NoDeploy, "initial deploy")
}

// finishCreate validates quotas, persists, and optionally deploys a new app.
func (s *Server) finishCreate(w http.ResponseWriter, r *http.Request, p *store.Project, a *store.App, deploy bool, desc string) {
	ctx := r.Context()
	if err := s.checkQuota(ctx, p, "", true, a.Replicas, a.MemoryMB); err != nil {
		errJSON(w, 403, "%v", err)
		return
	}
	if err := s.ensureVolumes(ctx, p, a); err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.Store.CreateApp(ctx, a); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(ctx, "app.created", p.ID, a.Name, fmt.Sprintf("app %s/%s created", p.Name, a.Name), map[string]any{"app_id": a.ID})
	if deploy && a.Image != "" {
		rel, err := s.Store.NewRelease(ctx, a, desc)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		s.Bus.Emit(ctx, "deploy.started", p.ID, a.Name, fmt.Sprintf("deploying %s v%d (%s)", a.Name, rel.Version, a.Image), map[string]any{"release": rel.Version})
		s.kick()
	}
	a, _ = s.Store.GetAppByID(ctx, a.ID)
	writeJSON(w, 201, a)
}

func (s *Server) getApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	if roleRank[p.Role] < roleRank["member"] {
		a.WebhookSecret = ""
	}
	cs, _ := s.Store.ListContainers(r.Context(), store.ContainerFilter{AppID: a.ID})
	if cs == nil {
		cs = []store.Container{}
	}
	writeJSON(w, 200, map[string]any{"app": a, "containers": cs})
}

func (s *Server) patchApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	var in appInput
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	changed, err := in.apply(a)
	if err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if err := s.checkQuota(r.Context(), p, a.ID, false, a.Replicas, a.MemoryMB); err != nil {
		errJSON(w, 403, "%v", err)
		return
	}
	if err := s.ensureVolumes(r.Context(), p, a); err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.Store.UpdateApp(r.Context(), a); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "app.updated", p.ID, a.Name, "app "+a.Name+" updated", nil)
	if changed && a.Image != "" && !in.NoDeploy {
		rel, err := s.Store.NewRelease(r.Context(), a, "config change")
		if err != nil {
			s.storeErr(w, err)
			return
		}
		s.Bus.Emit(r.Context(), "deploy.started", p.ID, a.Name, fmt.Sprintf("deploying %s v%d (config change)", a.Name, rel.Version), map[string]any{"release": rel.Version})
	}
	s.kick()
	a, _ = s.Store.GetAppByID(r.Context(), a.ID)
	writeJSON(w, 200, a)
}

func (s *Server) deleteApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	ctx := r.Context()
	// Scale to zero and wait briefly for agents to remove containers, so the
	// delete does not orphan running containers (agents also GC orphans).
	s.Store.SetReplicas(ctx, a.ID, 0)
	for _, pv := range mustPreviews(ctx, s.Store, a.ID) {
		s.Store.SetReplicas(ctx, pv.ID, 0)
	}
	s.kick()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		cs, _ := s.Store.ListContainers(ctx, store.ContainerFilter{AppID: a.ID})
		if len(cs) == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := s.Store.DeleteApp(ctx, a.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(ctx, "app.deleted", p.ID, a.Name, fmt.Sprintf("app %s/%s deleted", p.Name, a.Name), nil)
	w.WriteHeader(204)
}

func mustPreviews(ctx context.Context, st *store.Store, id string) []store.App {
	ps, _ := st.ListPreviews(ctx, id)
	return ps
}

func (s *Server) deployApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	var in struct {
		Image       string `json:"image"`
		Description string `json:"description"`
	}
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if in.Image != "" {
		a.Image = in.Image
		if err := s.Store.UpdateApp(r.Context(), a); err != nil {
			s.storeErr(w, err)
			return
		}
	}
	if a.Image == "" {
		errJSON(w, 400, "app has no image; pass one or push code with `launchit deploy`")
		return
	}
	if in.Description == "" {
		in.Description = "deploy " + a.Image
	}
	rel, err := s.Store.NewRelease(r.Context(), a, in.Description)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "deploy.started", p.ID, a.Name, fmt.Sprintf("deploying %s v%d (%s)", a.Name, rel.Version, a.Image), map[string]any{"release": rel.Version})
	s.kick()
	writeJSON(w, 200, rel)
}

func (s *Server) scaleApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	var in struct {
		Replicas int `json:"replicas"`
	}
	if err := decode(r, &in); err != nil || in.Replicas < 0 || in.Replicas > 100 {
		errJSON(w, 400, "replicas must be 0-100")
		return
	}
	if err := s.checkQuota(r.Context(), p, a.ID, false, in.Replicas, a.MemoryMB); err != nil {
		errJSON(w, 403, "%v", err)
		return
	}
	if err := s.Store.SetReplicas(r.Context(), a.ID, in.Replicas); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "app.scaled", p.ID, a.Name, fmt.Sprintf("%s scaled from %d to %d", a.Name, a.Replicas, in.Replicas), map[string]any{"replicas": in.Replicas})
	s.kick()
	a.Replicas = in.Replicas
	writeJSON(w, 200, a)
}

func (s *Server) restartApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	if a.Release == 0 {
		errJSON(w, 400, "app has never been deployed")
		return
	}
	cur, err := s.Store.GetRelease(r.Context(), a.ID, a.Release)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	a.AppSpec = cur.Spec
	rel, err := s.Store.NewRelease(r.Context(), a, "restart")
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "deploy.started", p.ID, a.Name, fmt.Sprintf("rolling restart of %s (v%d)", a.Name, rel.Version), nil)
	s.kick()
	writeJSON(w, 200, rel)
}

func (s *Server) listReleases(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	rs, err := s.Store.ListReleases(r.Context(), a.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if rs == nil {
		rs = []store.Release{}
	}
	writeJSON(w, 200, rs)
}

// rollbackApp creates a new release whose spec is copied from an older one.
func (s *Server) rollbackApp(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	var in struct {
		Version int `json:"version"`
	}
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if in.Version == 0 {
		in.Version = a.Release - 1
	}
	old, err := s.Store.GetRelease(r.Context(), a.ID, in.Version)
	if err != nil {
		errJSON(w, 404, "release v%d not found", in.Version)
		return
	}
	a.AppSpec = old.Spec
	if err := s.Store.UpdateApp(r.Context(), a); err != nil {
		s.storeErr(w, err)
		return
	}
	rel, err := s.Store.NewRelease(r.Context(), a, fmt.Sprintf("rollback to v%d", in.Version))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "deploy.rollback", p.ID, a.Name, fmt.Sprintf("rolling %s back to v%d as v%d", a.Name, in.Version, rel.Version), map[string]any{"from": in.Version, "release": rel.Version})
	s.kick()
	writeJSON(w, 200, rel)
}

func (s *Server) appContainers(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	cs, err := s.Store.ListContainers(r.Context(), store.ContainerFilter{AppID: a.ID})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if cs == nil {
		cs = []store.Container{}
	}
	writeJSON(w, 200, cs)
}

func (s *Server) allContainers(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	cs, err := s.Store.ListContainers(r.Context(), store.ContainerFilter{NodeID: r.URL.Query().Get("node")})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if cs == nil {
		cs = []store.Container{}
	}
	writeJSON(w, 200, cs)
}

// agentRequest calls a node agent's local API.
func (s *Server) agentRequest(ctx context.Context, nodeID, method, path string, q url.Values, body io.Reader) (*http.Response, error) {
	n, err := s.Store.GetNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if n.AgentURL == "" {
		return nil, fmt.Errorf("node %s has no agent URL", n.Name)
	}
	u := strings.TrimRight(n.AgentURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.JoinToken)
	resp, err := s.agents.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("agent %s: %s: %s", n.Name, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

// appLogs merges the log streams of every container of an app.
func (s *Server) appLogs(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	q := r.URL.Query()
	if q.Get("since") != "" || q.Get("until") != "" || q.Get("grep") != "" || q.Get("source") == "history" {
		s.historyLogs(w, r, a)
		return
	}
	tail := q.Get("tail")
	if tail == "" {
		tail = "100"
	}
	follow := q.Get("follow") == "true" || q.Get("follow") == "1"
	cs, err := s.Store.ListContainers(r.Context(), store.ContainerFilter{AppID: a.ID, ActiveOnly: true})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range cs {
		if c.DockerID == "" || c.NodeID == nil {
			continue
		}
		wg.Add(1)
		go func(c store.Container) {
			defer wg.Done()
			prefix := fmt.Sprintf("[%s.%d@%s v%d] ", a.Name, c.Slot, c.NodeName, c.Release)
			resp, err := s.agentRequest(r.Context(), *c.NodeID, "GET", "/logs", url.Values{
				"docker_id": {c.DockerID}, "tail": {tail}, "follow": {strconv.FormatBool(follow)}, "timestamps": {q.Get("timestamps")}}, nil)
			if err != nil {
				mu.Lock()
				fmt.Fprintf(w, "%s<error: %v>\n", prefix, err)
				mu.Unlock()
				return
			}
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 64*1024), 1<<20)
			for sc.Scan() {
				mu.Lock()
				io.WriteString(w, prefix+sc.Text()+"\n")
				if fl != nil && follow {
					fl.Flush()
				}
				mu.Unlock()
			}
		}(c)
	}
	wg.Wait()
}

func (s *Server) appStats(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	cs, err := s.Store.ListContainers(r.Context(), store.ContainerFilter{AppID: a.ID, ActiveOnly: true})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	type row struct {
		Container string  `json:"container"`
		Slot      int     `json:"slot"`
		Node      string  `json:"node"`
		State     string  `json:"state"`
		CPU       float64 `json:"cpu_percent"`
		MemBytes  int64   `json:"mem_bytes"`
		MemMB     float64 `json:"mem_mb"`
	}
	out := []row{}
	var total row
	for _, c := range cs {
		out = append(out, row{c.ID, c.Slot, c.NodeName, c.ActualState, c.CPUPercent, c.MemBytes, float64(c.MemBytes) / (1 << 20)})
		total.CPU += c.CPUPercent
		total.MemBytes += c.MemBytes
	}
	total.MemMB = float64(total.MemBytes) / (1 << 20)
	writeJSON(w, 200, map[string]any{"containers": out, "total_cpu_percent": total.CPU, "total_mem_mb": total.MemMB})
}

func (s *Server) listPreviews(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	ps, err := s.Store.ListPreviews(r.Context(), a.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if ps == nil {
		ps = []store.App{}
	}
	writeJSON(w, 200, ps)
}

func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, templates.List())
}

func (s *Server) instantiateTemplate(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	t, ok := templates.Get(r.PathValue("template"))
	if !ok {
		errJSON(w, 404, "unknown template %q", r.PathValue("template"))
		return
	}
	var in struct {
		Name    string   `json:"name"`
		Domains []string `json:"domains"`
	}
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if in.Name == "" {
		in.Name = t.Name
	}
	if !validName(in.Name) {
		errJSON(w, 400, "invalid name")
		return
	}
	pw := store.NewSecret()[:24]
	a, _ := t.Instantiate(in.Name, pw)
	a.ProjectID, a.Project = p.ID, p.Name
	if len(in.Domains) > 0 {
		dom := in.Domains
		if _, err := (&appInput{Domains: &dom}).apply(&a); err != nil {
			errJSON(w, 400, "%v", err)
			return
		}
	}
	host := fmt.Sprintf("%s.%s.%s", a.Name, p.Name, s.DNSDomain)
	conn := t.ConnectionString(host, pw)
	a.Env["LAUNCHIT_CONNECTION_URL"] = conn
	rec := &recorder{header: http.Header{}}
	s.finishCreate(rec, r, p, &a, true, "template "+t.Name)
	if rec.code != 201 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.code)
		w.Write(rec.body)
		return
	}
	created, _ := s.Store.GetApp(r.Context(), p.ID, a.Name)
	writeJSON(w, 201, map[string]any{"app": created, "connection_url": conn, "internal_host": host})
}

// recorder captures a handler's response for re-wrapping.
type recorder struct {
	header http.Header
	code   int
	body   []byte
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { r.body = append(r.body, b...); return len(b), nil }
func (r *recorder) WriteHeader(c int)           { r.code = c }
