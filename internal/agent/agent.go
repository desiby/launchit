// Package agent is the node agent. It registers the node with the control
// plane, converges the local Docker engine onto the containers assigned to
// it, health-checks them, reports observed state, serves logs and volume
// snapshots, runs the internal DNS resolver and maintains the WireGuard mesh.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/launchit/launchit/internal/dns"
	"github.com/launchit/launchit/internal/docker"
	"github.com/launchit/launchit/internal/natsx"
	"github.com/launchit/launchit/internal/store"
	"github.com/launchit/launchit/internal/version"
	"github.com/launchit/launchit/internal/wg"
)

type Config struct {
	ServerURL     string
	JoinToken     string
	Name          string
	Address       string // IP other nodes / the ingress use to reach this node
	Listen        string // agent API listen address, e.g. ":7070"
	AgentURL      string // advertised agent API URL
	DataDir       string
	DockerHost    string
	Labels        map[string]string
	DNS           bool
	DNSPort       int
	WireGuard     bool
	WGPort        int
	BindIP        string // host IP for published container ports
	HelperImage   string // image for snapshot helper containers
	SeaweedDriver string // docker volume plugin name for driver=seaweedfs
	SeaweedMount  string // if set, a SeaweedFS filer FUSE mount used instead of a plugin
	SyncInterval  time.Duration
	Log           *slog.Logger
}

type registration struct {
	NodeID          string `json:"node_id"`
	SubnetIndex     int    `json:"subnet_index"`
	ContainerSubnet string `json:"container_subnet"`
	Gateway         string `json:"gateway"`
	MeshIP          string `json:"mesh_ip"`
	NatsURL         string `json:"nats_url"`
	DNSDomain       string `json:"dns_domain"`
	ServerVersion   string `json:"server_version"`
}

type health struct {
	state    string // starting | healthy | unhealthy
	fails    int
	dockerID string
}

type backoff struct {
	next  time.Time
	delay time.Duration
	err   string
}

type Agent struct {
	cfg  Config
	log  *slog.Logger
	dk   *docker.Client
	hc   *http.Client
	reg  registration
	net  string
	key  wg.Key
	dns  *dns.Server
	nc   *natsx.Conn
	kick chan struct{}

	mu       sync.Mutex
	health   map[string]*health  // container id -> health
	backoff  map[string]*backoff // container id -> create backoff
	stats    map[string]docker.Stats
	drain    map[string]time.Time // container id -> when removal was first requested
	inflight map[string]bool      // container id -> being created (image pull etc.)
	reports  []store.ContainerReport
	meshMsg  string
	netMsg   string
	ship     *shipper
	// policyKey is the hash of the last applied isolation ruleset.
	policyKey string
}

// DrainGrace is how long a container keeps serving after the control plane
// retires it, so routers (which refresh every ~2s) stop sending it traffic
// before it is stopped.
const DrainGrace = 4 * time.Second

func New(cfg Config) (*Agent, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.SyncInterval == 0 {
		cfg.SyncInterval = 3 * time.Second
	}
	if cfg.WGPort == 0 {
		cfg.WGPort = wg.DefaultPort
	}
	if cfg.HelperImage == "" {
		cfg.HelperImage = "busybox:latest"
	}
	if cfg.SeaweedDriver == "" {
		cfg.SeaweedDriver = "seaweedfs"
	}
	if cfg.BindIP == "" {
		cfg.BindIP = "0.0.0.0"
	}
	dk, err := docker.New(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	return &Agent{cfg: cfg, log: cfg.Log, dk: dk, hc: &http.Client{Timeout: 30 * time.Second},
		kick: make(chan struct{}, 1), health: map[string]*health{}, backoff: map[string]*backoff{}, stats: map[string]docker.Stats{}, drain: map[string]time.Time{}, inflight: map[string]bool{}}, nil
}

func (a *Agent) trigger() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// ---- control-plane client ---------------------------------------------------------

func (a *Agent) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.cfg.ServerURL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.JoinToken)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &httpError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return fmt.Sprintf("control plane: %d %s", e.code, e.msg) }

func (a *Agent) register(ctx context.Context) error {
	info, err := a.dk.Info(ctx)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	wgEndpoint := ""
	if a.cfg.Address != "" {
		wgEndpoint = net.JoinHostPort(a.cfg.Address, strconv.Itoa(a.cfg.WGPort))
	}
	req := map[string]any{
		"name": a.cfg.Name, "address": a.cfg.Address, "agent_url": a.cfg.AgentURL, "cpus": info.NCPU,
		"memory_mb": int(info.MemTotal >> 20), "labels": a.cfg.Labels, "version": version.Version,
		"wg_public_key": a.key.Public, "wg_endpoint": wgEndpoint,
	}
	if err := a.call(ctx, "POST", "/v1/agent/register", req, &a.reg); err != nil {
		return err
	}
	a.log.Info("registered with control plane", "node_id", a.reg.NodeID, "subnet", a.reg.ContainerSubnet, "server", a.reg.ServerVersion)
	return nil
}

// ---- lifecycle ------------------------------------------------------------------------

// Run starts the agent and blocks until ctx is done.
func (a *Agent) Run(ctx context.Context) error {
	if err := os.MkdirAll(a.cfg.DataDir, 0o700); err != nil {
		return err
	}
	var err error
	if a.key, err = wg.LoadOrCreateKey(filepath.Join(a.cfg.DataDir, "wireguard.key")); err != nil {
		return err
	}
	for {
		if err = a.register(ctx); err == nil {
			break
		}
		var he *httpError
		if errors.As(err, &he) && (he.code == 401 || he.code == 409 || he.code == 400) {
			return err // misconfiguration: wrong token, incompatible version, bad name
		}
		a.log.Warn("registration failed; retrying", "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	a.net = "lit-" + a.cfg.Name
	// Docker 28+ drops packets addressed to container IPs that arrive on
	// another interface (e.g. the WireGuard mesh). nat-unprotected keeps
	// outbound NAT but allows routed access, which cross-node traffic needs.
	netOpts := map[string]string{}
	if info, err := a.dk.Info(ctx); err == nil && majorVersion(info.ServerVersion) >= 28 {
		netOpts["com.docker.network.bridge.gateway_mode_ipv4"] = "nat-unprotected"
	}
	if n, err := a.dk.NetworkEnsureSubnet(ctx, a.net, a.reg.ContainerSubnet, a.reg.Gateway, map[string]string{"launchit.managed": "true"}, netOpts); err != nil {
		if strings.Contains(err.Error(), "overlaps") {
			return fmt.Errorf("container network %s overlaps an existing Docker network on this host; start the control plane with --container-net (e.g. 10.220) to use another range: %w", a.reg.ContainerSubnet, err)
		}
		return fmt.Errorf("container network: %w", err)
	} else if len(netOpts) > 0 && n.Options["com.docker.network.bridge.gateway_mode_ipv4"] == "" {
		a.log.Warn("container network predates gateway_mode_ipv4=nat-unprotected; remove it (docker network rm " + a.net + ") with no containers attached so cross-node routing works")
	} else if len(n.IPAM.Config) > 0 && n.IPAM.Config[0].Subnet != a.reg.ContainerSubnet {
		a.log.Warn("container network exists with a different subnet; cross-node routing may not work", "have", n.IPAM.Config[0].Subnet, "want", a.reg.ContainerSubnet)
	}
	if a.cfg.DNS {
		a.dns = dns.New(a.reg.DNSDomain, a.log)
		addr := net.JoinHostPort(a.reg.Gateway, strconv.Itoa(a.cfg.DNSPort))
		go func() {
			if err := a.dns.ListenAndServe(addr); err != nil {
				a.log.Warn("internal DNS disabled", "addr", addr, "err", err)
				a.mu.Lock()
				a.dns = nil
				a.mu.Unlock()
			}
		}()
		defer func() {
			if a.dns != nil {
				a.dns.Close()
			}
		}()
	}
	if a.reg.NatsURL != "" {
		nc, err := natsx.Connect(a.natsURL(), "agent-"+a.cfg.Name, a.log)
		if err != nil {
			a.log.Warn("event bus unavailable; falling back to polling", "err", err)
		}
		a.nc = nc
		nc.Subscribe("node."+a.reg.NodeID+".sync", func(*natsx.Msg) { a.trigger() })
		nc.Subscribe("mesh.changed", func(*natsx.Msg) { go a.syncMesh(ctx) })
		defer nc.Close()
	}
	srv := &http.Server{Addr: a.cfg.Listen, Handler: a.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			a.log.Error("agent API stopped", "err", err)
		}
	}()
	defer srv.Shutdown(context.Background())

	a.ship = newShipper(a)
	a.ship.start(ctx)
	go a.statsLoop(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			a.heartbeat(hctx)
			cancel()
		}
	}()
	go func() {
		for {
			a.syncMesh(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
		}
	}()
	t := time.NewTicker(a.cfg.SyncInterval)
	defer t.Stop()
	for {
		sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := a.sync(sctx); err != nil && ctx.Err() == nil {
			a.log.Warn("sync failed", "err", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-a.kick:
		}
	}
}

// natsURL rewrites a loopback NATS host to the control plane's host, so a
// server that advertises nats://127.0.0.1 still works for remote agents.
func (a *Agent) natsURL() string {
	u, err := url.Parse(a.reg.NatsURL)
	if err != nil {
		return a.reg.NatsURL
	}
	if h := u.Hostname(); h == "127.0.0.1" || h == "localhost" || h == "0.0.0.0" || h == "" {
		if su, err := url.Parse(a.cfg.ServerURL); err == nil {
			u.Host = net.JoinHostPort(su.Hostname(), u.Port())
		}
	}
	return u.String()
}

// ---- reconciliation -----------------------------------------------------------------

func (a *Agent) labels() map[string]string { return map[string]string{"launchit.node": a.cfg.Name} }

func (a *Agent) sync(ctx context.Context) error {
	var as []store.Assignment
	if err := a.call(ctx, "GET", "/v1/agent/assignments?node_id="+url.QueryEscape(a.reg.NodeID), nil, &as); err != nil {
		return err
	}
	existing, err := a.dk.ContainerList(ctx, a.labels())
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	byID := map[string]docker.ContainerSummary{}
	for _, c := range existing {
		if id := c.Labels["launchit.container"]; id != "" {
			byID[id] = c
		}
	}
	want := map[string]bool{}
	var reports []store.ContainerReport
	running := map[string]store.Assignment{}
	dockerIDs := map[string]string{}
	var toCheck []*checkTarget
	for _, as := range as {
		want[as.ContainerID] = true
		dc, exists := byID[as.ContainerID]
		if as.DesiredState == "removed" {
			if exists && dc.State == "running" {
				a.mu.Lock()
				since, ok := a.drain[as.ContainerID]
				if !ok {
					since = time.Now()
					a.drain[as.ContainerID] = since
				}
				a.mu.Unlock()
				if time.Since(since) < DrainGrace {
					reports = append(reports, store.ContainerReport{ID: as.ContainerID, DockerID: dc.ID, State: "draining"})
					running[as.ContainerID], dockerIDs[as.ContainerID] = as, dc.ID // keep shipping its last lines
					go func() { time.Sleep(DrainGrace); a.trigger() }()
					continue
				}
			}
			if exists {
				a.log.Info("removing container", "app", as.App, "slot", as.Slot, "container", as.ContainerID)
				a.dk.ContainerStop(ctx, dc.ID, 10*time.Second)
				if err := a.dk.ContainerRemove(ctx, dc.ID, true); err != nil {
					reports = append(reports, store.ContainerReport{ID: as.ContainerID, DockerID: dc.ID, State: "exited", Error: err.Error()})
					continue
				}
			}
			a.forget(as.ContainerID)
			reports = append(reports, store.ContainerReport{ID: as.ContainerID, State: "removed"})
			continue
		}
		dockerID := dc.ID
		if !exists {
			if b := a.getBackoff(as.ContainerID); b != nil && time.Now().Before(b.next) {
				reports = append(reports, store.ContainerReport{ID: as.ContainerID, State: "failed", Error: b.err})
				continue
			}
			// Create asynchronously: image pulls can take minutes and must
			// not stall other containers or heartbeats.
			a.mu.Lock()
			busy := a.inflight[as.ContainerID]
			a.inflight[as.ContainerID] = true
			a.mu.Unlock()
			if !busy {
				go a.createAsync(as)
			}
			reports = append(reports, store.ContainerReport{ID: as.ContainerID, State: "pending"})
			continue
		} else if dc.State == "created" || dc.State == "exited" {
			// Docker's restart policy covers crashes; this covers containers
			// stopped by hand or never started.
			if b := a.getBackoff(as.ContainerID); b == nil || time.Now().After(b.next) {
				if err := a.dk.ContainerStart(ctx, dc.ID); err != nil {
					a.fail(as.ContainerID, err)
				}
			}
		}
		rep, target := a.observe(ctx, as, dockerID)
		reports = append(reports, rep)
		if rep.State == "running" || rep.State == "restarting" {
			running[as.ContainerID] = as
			dockerIDs[as.ContainerID] = dockerID
		}
		if target != nil {
			toCheck = append(toCheck, target)
		}
	}
	// Containers we manage that the control plane no longer knows about.
	for id, dc := range byID {
		if !want[id] {
			a.log.Info("removing orphaned container", "name", strings.TrimPrefix(firstName(dc.Names), "/"))
			a.dk.ContainerStop(ctx, dc.ID, 10*time.Second)
			a.dk.ContainerRemove(ctx, dc.ID, true)
			a.forget(id)
		}
	}
	a.runChecks(ctx, toCheck)
	if a.ship != nil {
		a.ship.sync(context.WithoutCancel(ctx), running, dockerIDs)
	}
	for i := range reports {
		a.mu.Lock()
		if h := a.health[reports[i].ID]; h != nil && reports[i].State == "running" {
			reports[i].Health = h.state
		}
		if st, ok := a.stats[reports[i].DockerID]; ok {
			reports[i].CPUPercent, reports[i].MemBytes = st.CPUPercent, st.MemUsage
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	a.reports = reports
	a.mu.Unlock()
	err = a.heartbeat(ctx)
	var he *httpError
	if errors.As(err, &he) && he.code == 404 {
		a.log.Warn("control plane does not know this node; re-registering")
		return a.register(ctx)
	}
	if msg := a.applyNetPolicy(ctx); msg != "" {
		a.mu.Lock()
		changed := msg != a.netMsg
		a.netMsg = msg
		a.mu.Unlock()
		if changed {
			a.log.Info(msg)
		}
	}
	if a.dns != nil {
		var recs map[string][]string
		if err := a.call(ctx, "GET", "/v1/agent/dns", nil, &recs); err == nil {
			a.dns.Set(recs)
		}
	}
	return err
}

// heartbeat sends the latest observed state; it doubles as the liveness
// signal, so it also runs on its own timer independent of sync.
func (a *Agent) heartbeat(ctx context.Context) error {
	a.mu.Lock()
	reps := append([]store.ContainerReport(nil), a.reports...)
	a.mu.Unlock()
	return a.call(ctx, "POST", "/v1/agent/heartbeat", map[string]any{"node_id": a.reg.NodeID, "reports": reps}, nil)
}

func (a *Agent) createAsync(as store.Assignment) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	start := time.Now()
	a.log.Info("starting container", "app", as.Project+"/"+as.App, "slot", as.Slot, "release", as.Release, "image", as.Spec.Image)
	_, err := a.create(ctx, as)
	if err != nil {
		a.log.Warn("container start failed", "app", as.App, "slot", as.Slot, "err", err)
		a.fail(as.ContainerID, err)
	} else {
		a.clearBackoff(as.ContainerID)
		a.log.Info("container started", "app", as.Project+"/"+as.App, "slot", as.Slot, "took", time.Since(start).Round(time.Millisecond))
	}
	a.mu.Lock()
	delete(a.inflight, as.ContainerID)
	a.mu.Unlock()
	a.trigger()
}

func firstName(n []string) string {
	if len(n) > 0 {
		return n[0]
	}
	return ""
}

func (a *Agent) getBackoff(id string) *backoff {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.backoff[id]
}

func (a *Agent) fail(id string, err error) *backoff {
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.backoff[id]
	if b == nil {
		b = &backoff{delay: 2 * time.Second}
		a.backoff[id] = b
	} else if b.delay < time.Minute {
		b.delay *= 2
	}
	b.next = time.Now().Add(b.delay)
	b.err = err.Error()
	return b
}

func (a *Agent) clearBackoff(id string) {
	a.mu.Lock()
	delete(a.backoff, id)
	a.mu.Unlock()
}

func (a *Agent) forget(id string) {
	a.mu.Lock()
	delete(a.drain, id)
	delete(a.backoff, id)
	delete(a.health, id)
	a.mu.Unlock()
}

// ensureImage makes ref available locally: pull from its registry, or for
// images built by the control plane without a registry, stream it from the
// server (docker save/load).
func (a *Agent) ensureImage(ctx context.Context, ref string) error {
	if _, err := a.dk.ImageInspect(ctx, ref); err == nil {
		return nil
	}
	if strings.HasPrefix(ref, "lit/") {
		req, _ := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(a.cfg.ServerURL, "/")+"/v1/agent/images?ref="+url.QueryEscape(ref), nil)
		req.Header.Set("Authorization", "Bearer "+a.cfg.JoinToken)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("fetch image %s from control plane: %s", ref, resp.Status)
		}
		a.log.Info("loading image from control plane", "image", ref)
		return a.dk.ImageLoad(ctx, resp.Body)
	}
	a.log.Info("pulling image", "image", ref)
	return a.dk.ImagePull(ctx, ref, nil)
}

func (a *Agent) containerName(as store.Assignment) string {
	suffix := as.ContainerID
	if i := strings.LastIndex(suffix, "_"); i >= 0 {
		suffix = suffix[i+1:]
	}
	if len(suffix) > 6 {
		suffix = suffix[:6]
	}
	return fmt.Sprintf("lit-%s-%s-%d-%s", as.Project, as.App, as.Slot, suffix)
}

func (a *Agent) create(ctx context.Context, as store.Assignment) (string, error) {
	spec := as.Spec
	if err := a.ensureImage(ctx, spec.Image); err != nil {
		return "", fmt.Errorf("image %s: %w", spec.Image, err)
	}
	env := []string{
		"LAUNCHIT_APP=" + as.App, "LAUNCHIT_PROJECT=" + as.Project, "LAUNCHIT_RELEASE=" + strconv.Itoa(as.Release),
		"LAUNCHIT_SLOT=" + strconv.Itoa(as.Slot), "LAUNCHIT_NODE=" + a.cfg.Name,
	}
	if spec.Port > 0 {
		env = append(env, "PORT="+strconv.Itoa(spec.Port))
	}
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	labels := map[string]string{
		"launchit.managed": "true", "launchit.node": a.cfg.Name, "launchit.container": as.ContainerID,
		"launchit.app": as.App, "launchit.project": as.Project, "launchit.release": strconv.Itoa(as.Release), "launchit.slot": strconv.Itoa(as.Slot),
	}
	cfg := &docker.ContainerConfig{
		Image:    spec.Image,
		Env:      env,
		Labels:   labels,
		Hostname: fmt.Sprintf("%s-%d", as.App, as.Slot),
		HostConfig: docker.HostConfig{
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			NetworkMode:   a.net,
			LogConfig:     &docker.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
		},
	}
	// Without launchit DNS, Docker aliases give node-local discovery. With it,
	// aliases must be left off: Docker's resolver answers aliases itself and
	// would hide replicas on other nodes.
	if a.dns == nil {
		cfg.NetworkingConfig = &docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{
			a.net: {Aliases: []string{as.App, fmt.Sprintf("%s.%s.%s", as.App, as.Project, a.reg.DNSDomain)}},
		}}
	}
	if len(spec.Cmd) > 0 {
		cfg.Cmd = spec.Cmd
	}
	if spec.MemoryMB > 0 {
		cfg.HostConfig.Memory = int64(spec.MemoryMB) << 20
	}
	if spec.CPUMillis > 0 {
		cfg.HostConfig.NanoCPUs = int64(spec.CPUMillis) * 1_000_000
	}
	if spec.Port > 0 {
		p := fmt.Sprintf("%d/tcp", spec.Port)
		cfg.ExposedPorts = map[string]struct{}{p: {}}
		cfg.HostConfig.PortBindings = map[string][]docker.PortBinding{p: {{HostIP: a.cfg.BindIP, HostPort: ""}}}
		if len(spec.Domains) > 0 {
			r := as.Project + "-" + as.App
			var rules []string
			for _, d := range spec.Domains {
				rules = append(rules, "Host(`"+d+"`)")
			}
			labels["traefik.enable"] = "true"
			labels["traefik.docker.network"] = a.net
			labels["traefik.http.routers."+r+".rule"] = strings.Join(rules, " || ")
			labels["traefik.http.services."+r+".loadbalancer.server.port"] = strconv.Itoa(spec.Port)
		}
	}
	if a.dns != nil {
		cfg.HostConfig.DNS = []string{a.reg.Gateway}
		cfg.HostConfig.DNSSearch = []string{as.Project + "." + a.reg.DNSDomain}
	}
	for _, m := range spec.Volumes {
		dname := as.VolumeNames[m.Volume]
		if dname == "" {
			return "", fmt.Errorf("volume %q does not exist in project %s", m.Volume, as.Project)
		}
		if err := a.ensureVolume(ctx, dname, as.VolumeDriver[m.Volume], map[string]string{"launchit.managed": "true", "launchit.project": as.Project}); err != nil {
			return "", fmt.Errorf("volume %s: %w", dname, err)
		}
		cfg.HostConfig.Mounts = append(cfg.HostConfig.Mounts, docker.Mount{Type: "volume", Source: dname, Target: m.Path})
	}
	name := a.containerName(as)
	id, err := a.dk.ContainerCreate(ctx, name, cfg)
	var ae *docker.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict {
		a.dk.ContainerRemove(ctx, name, true) // stale container with our name
		id, err = a.dk.ContainerCreate(ctx, name, cfg)
	}
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.health[as.ContainerID] = &health{state: "starting", dockerID: id}
	a.mu.Unlock()
	if err := a.dk.ContainerStart(ctx, id); err != nil {
		return id, err
	}
	return id, nil
}

// ensureVolume creates a Docker volume for a launchit volume. SeaweedFS
// volumes are either a bind into the node's SeaweedFS FUSE mount (every
// node mounts the same filer, so data follows containers between nodes)
// or, without a mount, a SeaweedFS Docker volume plugin.
func (a *Agent) ensureVolume(ctx context.Context, dname, kind string, labels map[string]string) error {
	switch {
	case kind == "seaweedfs" && a.cfg.SeaweedMount != "":
		dir := filepath.Join(a.cfg.SeaweedMount, dname)
		if err := os.MkdirAll(dir, 0o777); err != nil {
			return fmt.Errorf("seaweedfs mount %s: %w", a.cfg.SeaweedMount, err)
		}
		os.Chmod(dir, 0o777) // containers run as arbitrary uids
		_, err := a.dk.VolumeEnsure(ctx, dname, "local", map[string]string{"type": "none", "o": "bind", "device": dir}, labels)
		return err
	case kind == "seaweedfs":
		_, err := a.dk.VolumeEnsure(ctx, dname, a.cfg.SeaweedDriver, nil, labels)
		return err
	default:
		_, err := a.dk.VolumeEnsure(ctx, dname, "local", nil, labels)
		return err
	}
}

func majorVersion(v string) int {
	n := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}

type checkTarget struct {
	id, ip, path string
	port         int
}

// observe inspects a container and builds its report.
func (a *Agent) observe(ctx context.Context, as store.Assignment, dockerID string) (store.ContainerReport, *checkTarget) {
	rep := store.ContainerReport{ID: as.ContainerID, DockerID: dockerID}
	if dockerID == "" {
		rep.State = "pending"
		return rep, nil
	}
	ci, err := a.dk.ContainerInspect(ctx, dockerID)
	if err != nil {
		rep.State, rep.Error = "unknown", err.Error()
		return rep, nil
	}
	rep.State = ci.State.Status
	rep.RestartCount = ci.RestartCount
	if ci.State.Error != "" {
		rep.Error = ci.State.Error
	} else if ci.State.Status == "exited" {
		rep.Error = fmt.Sprintf("exited with code %d", ci.State.ExitCode)
	} else if b := a.getBackoff(as.ContainerID); b != nil {
		rep.Error = b.err
	}
	if n, ok := ci.NetworkSettings.Networks[a.net]; ok {
		rep.IP = n.IPAddress
	}
	if as.Spec.Port > 0 {
		if pb := ci.NetworkSettings.Ports[fmt.Sprintf("%d/tcp", as.Spec.Port)]; len(pb) > 0 {
			rep.HostPort, _ = strconv.Atoi(pb[0].HostPort)
		}
	}
	a.mu.Lock()
	h := a.health[as.ContainerID]
	if h == nil || h.dockerID != dockerID {
		h = &health{state: "starting", dockerID: dockerID}
		a.health[as.ContainerID] = h
	}
	a.mu.Unlock()
	if rep.State != "running" {
		return rep, nil
	}
	if as.Spec.Port == 0 || rep.IP == "" {
		a.mu.Lock()
		h.state = "none"
		a.mu.Unlock()
		return rep, nil
	}
	return rep, &checkTarget{id: as.ContainerID, ip: rep.IP, port: as.Spec.Port, path: as.Spec.HealthPath}
}

// runChecks probes containers concurrently. With a health_path an HTTP
// GET must return < 500; otherwise a TCP connect must succeed. Three
// consecutive failures mark a container unhealthy (and out of rotation).
func (a *Agent) runChecks(ctx context.Context, ts []*checkTarget) {
	var wg sync.WaitGroup
	for _, t := range ts {
		wg.Add(1)
		go func(t *checkTarget) {
			defer wg.Done()
			ok := probe(ctx, t)
			a.mu.Lock()
			defer a.mu.Unlock()
			h := a.health[t.id]
			if h == nil {
				return
			}
			if ok {
				h.state, h.fails = "healthy", 0
				return
			}
			h.fails++
			if h.state == "healthy" && h.fails >= 3 {
				h.state = "unhealthy"
			}
		}(t)
	}
	wg.Wait()
}

func probe(ctx context.Context, t *checkTarget) bool {
	addr := net.JoinHostPort(t.ip, strconv.Itoa(t.port))
	if t.path == "" {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, "GET", "http://"+addr+t.path, nil)
	req.Header.Set("User-Agent", "launchit-healthcheck")
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

func (a *Agent) statsLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		cs, err := a.dk.ContainerList(ctx, a.labels())
		if err != nil {
			continue
		}
		next := map[string]docker.Stats{}
		for _, c := range cs {
			if c.State != "running" {
				continue
			}
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			st, err := a.dk.ContainerStats(sctx, c.ID)
			cancel()
			if err == nil {
				next[c.ID] = *st
			}
		}
		a.mu.Lock()
		a.stats = next
		a.mu.Unlock()
	}
}

func (a *Agent) syncMesh(ctx context.Context) {
	var peers []wg.Peer
	if err := a.call(ctx, "GET", "/v1/agent/peers?node_id="+url.QueryEscape(a.reg.NodeID), nil, &peers); err != nil {
		return
	}
	conf := wg.Render(a.key, a.cfg.WGPort, peers)
	path := filepath.Join(a.cfg.DataDir, "lit0.conf")
	os.WriteFile(path, []byte(conf), 0o600)
	msg := ""
	switch {
	case len(peers) == 0:
		msg = "single node: WireGuard mesh not needed"
	case !a.cfg.WireGuard:
		msg = "WireGuard disabled (--wireguard=false); cross-node container IPs will not route"
	case !wg.Available():
		msg = "wg/ip tools not found; wrote " + path + " but could not apply it"
	default:
		if err := wg.Apply("lit0", a.reg.MeshIP, conf, peers); err != nil {
			msg = "WireGuard apply failed: " + err.Error()
		} else {
			msg = fmt.Sprintf("WireGuard mesh up with %d peer(s)", len(peers))
		}
	}
	a.mu.Lock()
	changed := msg != a.meshMsg
	a.meshMsg = msg
	a.mu.Unlock()
	if changed {
		a.log.Info(msg)
	}
}
