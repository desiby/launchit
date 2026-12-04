package api

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/launchit/launchit/internal/objstore"
	"github.com/launchit/launchit/internal/store"
	"github.com/launchit/launchit/internal/version"
)

// ---- agent protocol -------------------------------------------------------------

type registerReq struct {
	Name        string            `json:"name"`
	Address     string            `json:"address"`
	AgentURL    string            `json:"agent_url"`
	CPUs        int               `json:"cpus"`
	MemoryMB    int               `json:"memory_mb"`
	Labels      map[string]string `json:"labels"`
	Version     string            `json:"version"`
	WGPublicKey string            `json:"wg_public_key"`
	WGEndpoint  string            `json:"wg_endpoint"`
}

// RegisterResp tells an agent its identity and network settings.
type RegisterResp struct {
	NodeID          string `json:"node_id"`
	SubnetIndex     int    `json:"subnet_index"`
	ContainerSubnet string `json:"container_subnet"`
	ContainerCIDR   string `json:"container_cidr"`
	Gateway         string `json:"gateway"`
	MeshIP          string `json:"mesh_ip"`
	MeshCIDR        string `json:"mesh_cidr"`
	NatsURL         string `json:"nats_url"`
	DNSDomain       string `json:"dns_domain"`
	ServerVersion   string `json:"server_version"`
}

func (s *Server) netFor(idx int) (subnet, gw, mesh string) {
	return fmt.Sprintf("%s.%d.0/24", s.ContainerNet, idx), fmt.Sprintf("%s.%d.1", s.ContainerNet, idx), fmt.Sprintf("%s.0.%d", s.MeshNet, idx)
}

func (s *Server) natsURLWithToken() string {
	if s.NatsURL == "" {
		return ""
	}
	u, err := url.Parse(s.NatsURL)
	if err != nil {
		return s.NatsURL
	}
	u.User = url.User(s.JoinToken)
	return u.String()
}

func (s *Server) agentRegister(w http.ResponseWriter, r *http.Request) {
	var in registerReq
	if err := decode(r, &in); err != nil || !validName(in.Name) {
		errJSON(w, 400, "invalid registration (node name must be a lowercase DNS label)")
		return
	}
	if !version.Compatible(in.Version) {
		errJSON(w, 409, "agent %s is not compatible with control plane %s; upgrade the agent", in.Version, version.Version)
		return
	}
	n := &store.Node{Name: in.Name, Address: in.Address, AgentURL: in.AgentURL, CPUs: in.CPUs, MemoryMB: in.MemoryMB,
		Labels: in.Labels, Version: in.Version, WGPublicKey: in.WGPublicKey, WGEndpoint: in.WGEndpoint}
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	joined, err := s.Store.RegisterNode(r.Context(), n)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if joined {
		s.Bus.Emit(r.Context(), "node.joined", "", n.Name, fmt.Sprintf("node %s joined (%d CPUs, %d MB, %s)", n.Name, n.CPUs, n.MemoryMB, n.Address), map[string]any{"node_id": n.ID})
		s.Bus.Hint("mesh.changed")
		s.kick()
	}
	subnet, gw, mesh := s.netFor(n.SubnetIndex)
	writeJSON(w, 200, RegisterResp{
		NodeID: n.ID, SubnetIndex: n.SubnetIndex, ContainerSubnet: subnet, Gateway: gw, MeshIP: mesh,
		ContainerCIDR: s.ContainerNet + ".0.0/16", MeshCIDR: s.MeshNet + ".0.0/16",
		NatsURL: s.natsURLWithToken(), DNSDomain: s.DNSDomain, ServerVersion: version.Version,
	})
}

type heartbeatReq struct {
	NodeID  string                  `json:"node_id"`
	Reports []store.ContainerReport `json:"reports"`
}

func (s *Server) agentHeartbeat(w http.ResponseWriter, r *http.Request) {
	var in heartbeatReq
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	ctx := r.Context()
	back, err := s.Store.Heartbeat(ctx, in.NodeID)
	if err != nil {
		errJSON(w, 404, "unknown node; re-register")
		return
	}
	if back {
		n, _ := s.Store.GetNode(ctx, in.NodeID)
		if n != nil {
			s.Bus.Emit(ctx, "node.joined", "", n.Name, "node "+n.Name+" is back online", map[string]any{"node_id": n.ID})
		}
	}
	changed := false
	for _, rep := range in.Reports {
		prev, appID, err := s.Store.ApplyReport(ctx, in.NodeID, rep)
		if err != nil {
			continue
		}
		if prev != rep.State {
			changed = true
			if rep.State == "running" {
				if a, err := s.Store.GetAppByID(ctx, appID); err == nil {
					s.Bus.Emit(ctx, "container.started", a.ProjectID, a.Name, fmt.Sprintf("container %s of %s is running", rep.ID, a.Name), map[string]any{"container_id": rep.ID})
				}
			}
		}
	}
	if changed {
		s.kick()
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) agentAssignments(w http.ResponseWriter, r *http.Request) {
	as, err := s.Store.Assignments(r.Context(), r.URL.Query().Get("node_id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if as == nil {
		as = []store.Assignment{}
	}
	writeJSON(w, 200, as)
}

// Peer is a WireGuard mesh peer.
type Peer struct {
	Name       string   `json:"name"`
	PublicKey  string   `json:"public_key"`
	Endpoint   string   `json:"endpoint"`
	AllowedIPs []string `json:"allowed_ips"`
	MeshIP     string   `json:"mesh_ip"`
	Subnet     string   `json:"subnet"`
}

func (s *Server) agentPeers(w http.ResponseWriter, r *http.Request) {
	self := r.URL.Query().Get("node_id")
	nodes, err := s.Store.ListNodes(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	peers := []Peer{}
	for _, n := range nodes {
		if n.ID == self || n.WGPublicKey == "" || n.Status == "down" {
			continue
		}
		subnet, _, mesh := s.netFor(n.SubnetIndex)
		peers = append(peers, Peer{Name: n.Name, PublicKey: n.WGPublicKey, Endpoint: n.WGEndpoint,
			AllowedIPs: []string{mesh + "/32", subnet}, MeshIP: mesh, Subnet: subnet})
	}
	writeJSON(w, 200, peers)
}

// agentDNS returns service-discovery records:
//
//	<app>.<project>.<domain>         -> all ready container IPs
//	<slot>.<app>.<project>.<domain>  -> one replica
func (s *Server) agentDNS(w http.ResponseWriter, r *http.Request) {
	eps, err := s.Store.Endpoints(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	cs, _ := s.Store.ListContainers(r.Context(), store.ContainerFilter{ActiveOnly: true})
	slot := map[string]int{}
	for _, c := range cs {
		slot[c.ID] = c.Slot
	}
	recs := map[string][]string{}
	for _, e := range eps {
		if e.IP == "" {
			continue
		}
		base := fmt.Sprintf("%s.%s.%s", e.App, e.Project, s.DNSDomain)
		recs[base] = append(recs[base], e.IP)
		k := fmt.Sprintf("%d.%s", slot[e.Container], base)
		recs[k] = append(recs[k], e.IP)
	}
	writeJSON(w, 200, recs)
}

func (s *Server) agentNetPolicy(w http.ResponseWriter, r *http.Request) {
	ips, err := s.Store.ProjectIPs(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"isolation": s.ProjectIsolation, "container_cidr": s.ContainerNet + ".0.0/16", "projects": ips})
}

func (s *Server) agentEndpoints(w http.ResponseWriter, r *http.Request) {
	eps, err := s.Store.Endpoints(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if eps == nil {
		eps = []store.Endpoint{}
	}
	writeJSON(w, 200, eps)
}

func (s *Server) snapshotBackend(name string) (objstore.Store, error) {
	if name == "" {
		name = "local"
	}
	st := s.SnapshotStores[name]
	if st == nil {
		return nil, fmt.Errorf("snapshot store %q is not configured on this server", name)
	}
	return st, nil
}

func snapshotKey(id string) string { return id + ".tar" }

// agentPutSnapshot receives a volume archive from an agent, spools it to
// a temp file (S3 needs the length up front) and hands it to the
// snapshot's backend.
func (s *Server) agentPutSnapshot(w http.ResponseWriter, r *http.Request) {
	sn, err := s.Store.GetSnapshot(r.Context(), r.PathValue("snapshot"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	st, err := s.snapshotBackend(sn.Store)
	if err != nil {
		errJSON(w, 500, "%v", err)
		return
	}
	tmpDir := filepath.Join(s.DataDir, "tmp")
	os.MkdirAll(tmpDir, 0o700)
	f, err := os.CreateTemp(tmpDir, sn.ID+"-*.tar")
	if err != nil {
		errJSON(w, 500, "%v", err)
		return
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, r.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		errJSON(w, 500, "upload failed: %v", err)
		return
	}
	if err := st.PutFile(r.Context(), snapshotKey(sn.ID), f.Name()); err != nil {
		errJSON(w, 502, "storing snapshot in %s: %v", st.Name(), err)
		return
	}
	writeJSON(w, 200, map[string]int64{"bytes": n})
}

func (s *Server) agentGetSnapshot(w http.ResponseWriter, r *http.Request) {
	sn, err := s.Store.GetSnapshot(r.Context(), r.PathValue("snapshot"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	st, err := s.snapshotBackend(sn.Store)
	if err != nil {
		errJSON(w, 500, "%v", err)
		return
	}
	rc, err := st.Get(r.Context(), snapshotKey(sn.ID))
	if err != nil {
		errJSON(w, 404, "snapshot archive: %v", err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/x-tar")
	io.Copy(w, rc)
}

// traefikConfig serves Traefik's HTTP provider format so a Traefik instance
// on any node routes every app's domains to its ready containers anywhere
// in the cluster. Configure Traefik with:
//
//	providers.http.endpoint = "http://<server>:8080/v1/traefik?token=<join-token>"
func (s *Server) traefikConfig(w http.ResponseWriter, r *http.Request) {
	eps, err := s.Store.Endpoints(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	type server struct {
		URL string `json:"url"`
	}
	routers := map[string]any{}
	services := map[string]any{}
	groups := map[string][]store.Endpoint{}
	for _, e := range eps {
		if len(e.Domains) == 0 || e.HostPort == 0 {
			continue
		}
		k := e.Project + "-" + e.App
		groups[k] = append(groups[k], e)
	}
	for k, es := range groups {
		var rules []string
		for _, d := range es[0].Domains {
			rules = append(rules, "Host(`"+d+"`)")
		}
		router := map[string]any{"rule": strings.Join(rules, " || "), "service": k, "entryPoints": []string{"web"}}
		if s.ACMEResolver != "" {
			router["entryPoints"] = []string{"websecure"}
			router["tls"] = map[string]string{"certResolver": s.ACMEResolver}
			routers[k+"-http"] = map[string]any{"rule": router["rule"], "service": k, "entryPoints": []string{"web"}, "middlewares": []string{"lit-https"}}
		}
		routers[k] = router
		var servers []server
		for _, e := range es {
			servers = append(servers, server{URL: fmt.Sprintf("http://%s:%d", e.NodeAddr, e.HostPort)})
		}
		sort.Slice(servers, func(i, j int) bool { return servers[i].URL < servers[j].URL })
		services[k] = map[string]any{"loadBalancer": map[string]any{"servers": servers, "passHostHeader": true}}
	}
	cfg := map[string]any{"http": map[string]any{"routers": routers, "services": services,
		"middlewares": map[string]any{"lit-https": map[string]any{"redirectScheme": map[string]any{"scheme": "https", "permanent": true}}}}}
	if len(routers) == 0 {
		// Traefik rejects empty router maps from the HTTP provider in some versions.
		cfg = map[string]any{"http": map[string]any{"middlewares": map[string]any{"lit-https": map[string]any{"redirectScheme": map[string]any{"scheme": "https"}}}}}
	}
	writeJSON(w, 200, cfg)
}

// ---- nodes (user API) -----------------------------------------------------------------

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request, u *store.User) {
	nodes, err := s.Store.ListNodes(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if nodes == nil {
		nodes = []store.Node{}
	}
	if !u.IsAdmin {
		for i := range nodes {
			nodes[i].AgentURL, nodes[i].WGPublicKey, nodes[i].WGEndpoint = "", "", ""
		}
	}
	writeJSON(w, 200, nodes)
}

func (s *Server) getNode(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	n, err := s.Store.GetNode(r.Context(), r.PathValue("node"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	cs, _ := s.Store.ListContainers(r.Context(), store.ContainerFilter{NodeID: n.ID})
	if cs == nil {
		cs = []store.Container{}
	}
	writeJSON(w, 200, map[string]any{"node": n, "containers": cs})
}

func (s *Server) setNodeStatus(w http.ResponseWriter, r *http.Request, u *store.User, status string) {
	if !requireAdmin(w, u) {
		return
	}
	n, err := s.Store.GetNode(r.Context(), r.PathValue("node"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.Store.SetNodeStatus(r.Context(), n.ID, status); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "node."+status, "", n.Name, fmt.Sprintf("node %s set to %s by %s", n.Name, status, u.Email), map[string]any{"node_id": n.ID})
	s.kick()
	n.Status = status
	writeJSON(w, 200, n)
}

func (s *Server) drainNode(w http.ResponseWriter, r *http.Request, u *store.User) {
	s.setNodeStatus(w, r, u, "draining")
}

func (s *Server) activateNode(w http.ResponseWriter, r *http.Request, u *store.User) {
	s.setNodeStatus(w, r, u, "ready")
}

func (s *Server) deleteNode(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	n, err := s.Store.GetNode(r.Context(), r.PathValue("node"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	cs, _ := s.Store.ListContainers(r.Context(), store.ContainerFilter{NodeID: n.ID, ActiveOnly: true})
	if len(cs) > 0 && n.Status != "down" {
		errJSON(w, 409, "node %s still runs %d containers; drain it first", n.Name, len(cs))
		return
	}
	if err := s.Store.DeleteNode(r.Context(), n.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "node.left", "", n.Name, "node "+n.Name+" removed from cluster", nil)
	s.Bus.Hint("mesh.changed")
	s.kick()
	w.WriteHeader(204)
}

func (s *Server) clusterInfo(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !requireAdmin(w, u) {
		return
	}
	writeJSON(w, 200, map[string]any{
		"version": version.Version, "join_token": s.JoinToken, "nats_url": s.NatsURL,
		"container_cidr": s.ContainerNet + ".0.0/16", "mesh_cidr": s.MeshNet + ".0.0/16", "dns_domain": s.DNSDomain,
		"leader": s.Elector != nil && s.Elector.IsLeader(), "registry": s.Registry,
		"snapshot_store": s.SnapshotStores[s.SnapshotStore].Describe(), "project_isolation": s.ProjectIsolation,
	})
}

// ---- metrics ------------------------------------------------------------------------------

// metrics exposes Prometheus text-format metrics for the whole cluster.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if !s.PublicMetrics {
		u, err := s.Store.UserByToken(r.Context(), bearer(r))
		if err != nil || !u.IsAdmin {
			errJSON(w, 401, "admin token required (or start the server with --public-metrics)")
			return
		}
	}
	ctx := r.Context()
	nodes, _ := s.Store.ListNodes(ctx)
	apps, _ := s.Store.ListApps(ctx, "")
	cs, _ := s.Store.ListContainers(ctx, store.ContainerFilter{ActiveOnly: true})
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	p("# HELP launchit_up Control plane is up.\n# TYPE launchit_up gauge\nlaunchit_up 1")
	p("# HELP launchit_leader Whether this replica is the reconciler leader.\n# TYPE launchit_leader gauge")
	leader := 0
	if s.Elector != nil && s.Elector.IsLeader() {
		leader = 1
	}
	p("launchit_leader %d", leader)
	p("# HELP launchit_node_up Node status (1=ready).\n# TYPE launchit_node_up gauge")
	for _, n := range nodes {
		v := 0
		if n.Status == "ready" {
			v = 1
		}
		p(`launchit_node_up{node=%q,status=%q} %d`, n.Name, n.Status, v)
	}
	p("# HELP launchit_node_memory_reserved_mb Memory reserved by scheduled containers.\n# TYPE launchit_node_memory_reserved_mb gauge")
	for _, n := range nodes {
		p(`launchit_node_memory_reserved_mb{node=%q} %d`, n.Name, n.ReservedMemMB)
		p(`launchit_node_memory_capacity_mb{node=%q} %d`, n.Name, n.MemoryMB)
	}
	p("# HELP launchit_app_replicas_desired Desired replicas.\n# TYPE launchit_app_replicas_desired gauge")
	for _, a := range apps {
		p(`launchit_app_replicas_desired{project=%q,app=%q} %d`, a.Project, a.Name, a.Replicas)
		p(`launchit_app_replicas_running{project=%q,app=%q} %d`, a.Project, a.Name, a.Running)
		p(`launchit_app_release{project=%q,app=%q} %d`, a.Project, a.Name, a.Release)
	}
	appProject := map[string]string{}
	for _, a := range apps {
		appProject[a.ID] = a.Project
	}
	p("# HELP launchit_container_cpu_percent Container CPU usage.\n# TYPE launchit_container_cpu_percent gauge")
	for _, c := range cs {
		l := fmt.Sprintf(`project=%q,app=%q,slot="%d",node=%q`, appProject[c.AppID], c.AppName, c.Slot, c.NodeName)
		p(`launchit_container_cpu_percent{%s} %.3f`, l, c.CPUPercent)
		p(`launchit_container_memory_bytes{%s} %d`, l, c.MemBytes)
		p(`launchit_container_restarts_total{%s} %d`, l, c.RestartCount)
	}
}
