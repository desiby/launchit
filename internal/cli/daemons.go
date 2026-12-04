package cli

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/launchit/launchit/internal/agent"
	"github.com/launchit/launchit/internal/api"
	"github.com/launchit/launchit/internal/docker"
	"github.com/launchit/launchit/internal/ingress"
	"github.com/launchit/launchit/internal/natsx"
	"github.com/launchit/launchit/internal/objstore"
	"github.com/launchit/launchit/internal/reconciler"
	"github.com/launchit/launchit/internal/store"
	"github.com/launchit/launchit/internal/version"
)

func logger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// outboundIP guesses the address other machines use to reach this host.
func outboundIP() string {
	c, err := net.Dial("udp", "192.0.2.1:9") // TEST-NET, no packet is sent
	if err != nil {
		return "127.0.0.1"
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// ---- server ----------------------------------------------------------------------

type serverOpts struct {
	listen, db, dataDir, natsListen, natsURL, natsAdvertise, registry string
	containerNet, meshNet, dnsDomain, acme, adminEmail, joinToken     string
	publicURL, logLevel, snapshotStore                                string
	logRetention, metricRetention                                     time.Duration
	publicMetrics, noDocker, isolation                                bool
}

func serverFlags(fs *flag.FlagSet) *serverOpts {
	o := &serverOpts{}
	fs.StringVar(&o.listen, "listen", env("LAUNCHIT_LISTEN", ":8080"), "API listen address")
	fs.StringVar(&o.db, "db", env("LAUNCHIT_DB", ""), "PostgreSQL DSN, e.g. postgres://user:pass@host:5432/launchit")
	fs.StringVar(&o.dataDir, "data-dir", env("LAUNCHIT_DATA_DIR", "/var/lib/launchit"), "directory for snapshots and secrets")
	fs.StringVar(&o.natsListen, "nats-listen", env("LAUNCHIT_NATS_LISTEN", ":4222"), "embedded NATS broker address (empty to disable)")
	fs.StringVar(&o.natsURL, "nats-url", env("LAUNCHIT_NATS_URL", ""), "external NATS URL (overrides the embedded broker)")
	fs.StringVar(&o.natsAdvertise, "nats-advertise", env("LAUNCHIT_NATS_ADVERTISE", ""), "NATS URL agents should use (default derived)")
	fs.StringVar(&o.registry, "registry", env("LAUNCHIT_REGISTRY", ""), "registry to push built images to (optional)")
	fs.StringVar(&o.containerNet, "container-net", env("LAUNCHIT_CONTAINER_NET", "10.210"), "first two octets of the container /16")
	fs.StringVar(&o.meshNet, "mesh-net", env("LAUNCHIT_MESH_NET", "10.211"), "first two octets of the WireGuard mesh /16")
	fs.StringVar(&o.dnsDomain, "dns-domain", env("LAUNCHIT_DNS_DOMAIN", "internal"), "internal service discovery domain")
	fs.StringVar(&o.acme, "acme-resolver", env("LAUNCHIT_ACME_RESOLVER", ""), "Traefik certResolver name for TLS routes")
	fs.StringVar(&o.adminEmail, "admin-email", env("LAUNCHIT_ADMIN_EMAIL", "admin@localhost"), "email of the bootstrap admin")
	fs.StringVar(&o.joinToken, "join-token", env("LAUNCHIT_JOIN_TOKEN", ""), "agent join token (generated and stored if empty)")
	fs.StringVar(&o.publicURL, "public-url", env("LAUNCHIT_PUBLIC_URL", ""), "URL agents and the CLI use to reach this server")
	fs.StringVar(&o.logLevel, "log-level", env("LAUNCHIT_LOG_LEVEL", "info"), "debug|info|warn|error")
	fs.StringVar(&o.snapshotStore, "snapshot-store", env("LAUNCHIT_SNAPSHOT_STORE", "local"), "where volume snapshots are kept: local, or s3://bucket/prefix?endpoint=URL&region=R (credentials from AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY)")
	fs.DurationVar(&o.logRetention, "log-retention", envDuration("LAUNCHIT_LOG_RETENTION", 72*time.Hour), "how long container logs are kept")
	fs.DurationVar(&o.metricRetention, "metric-retention", envDuration("LAUNCHIT_METRIC_RETENTION", 14*24*time.Hour), "how long per-app metric history is kept")
	fs.BoolVar(&o.publicMetrics, "public-metrics", envBool("LAUNCHIT_PUBLIC_METRICS", false), "serve /metrics without a token")
	fs.BoolVar(&o.isolation, "project-isolation", envBool("LAUNCHIT_PROJECT_ISOLATION", true), "block container traffic between projects")
	fs.BoolVar(&o.noDocker, "no-docker", envBool("LAUNCHIT_NO_DOCKER", false), "disable image builds on this host")
	return o
}

// startServer runs the control plane; it returns once the API is serving.
func startServer(ctx context.Context, o *serverOpts, log *slog.Logger) (adminToken, joinToken, publicURL string, done <-chan error, err error) {
	if o.db == "" {
		return "", "", "", nil, fmt.Errorf("--db (or LAUNCHIT_DB) is required")
	}
	if err := os.MkdirAll(o.dataDir, 0o700); err != nil {
		return "", "", "", nil, err
	}
	var st *store.Store
	for i := 0; ; i++ {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		st, err = store.Open(cctx, o.db)
		cancel()
		if err == nil {
			break
		}
		if i >= 20 || ctx.Err() != nil {
			return "", "", "", nil, fmt.Errorf("database: %w", err)
		}
		log.Warn("waiting for database", "err", err)
		time.Sleep(time.Second)
	}
	n, err := st.Migrate(ctx)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("migrate: %w", err)
	}
	if n > 0 {
		log.Info("applied database migrations", "count", n)
	}
	joinToken = o.joinToken
	if joinToken == "" {
		joinToken, err = st.EnsureSetting(ctx, "join_token", "join_"+store.NewSecret())
		if err != nil {
			return "", "", "", nil, err
		}
	}
	tokenFile := filepath.Join(o.dataDir, "admin-token")
	if users, _ := st.CountUsers(ctx); users == 0 {
		u, err := st.CreateUser(ctx, o.adminEmail, "Administrator", true)
		if err != nil {
			return "", "", "", nil, err
		}
		adminToken, err = st.CreateToken(ctx, u.ID, "bootstrap")
		if err != nil {
			return "", "", "", nil, err
		}
		os.WriteFile(tokenFile, []byte(adminToken+"\n"), 0o600)
		if _, err := st.CreateProject(ctx, "default", u.ID); err != nil && !strings.Contains(err.Error(), "23505") {
			return "", "", "", nil, err
		}
		log.Info("bootstrapped admin user and 'default' project", "email", o.adminEmail, "token_file", tokenFile)
	} else if b, err := os.ReadFile(tokenFile); err == nil {
		adminToken = strings.TrimSpace(string(b))
	}

	// Event bus: external NATS, or the embedded broker.
	natsURL := o.natsURL
	if natsURL == "" && o.natsListen != "" {
		broker := natsx.NewServer(joinToken, log)
		ln := o.natsListen
		go func() {
			if err := broker.ListenAndServe(ln); err != nil && ctx.Err() == nil {
				log.Error("embedded NATS broker stopped", "err", err)
			}
		}()
		go func() { <-ctx.Done(); broker.Close() }()
		_, port, _ := net.SplitHostPort(ln)
		natsURL = "nats://" + joinToken + "@127.0.0.1:" + port
		if o.natsAdvertise == "" {
			o.natsAdvertise = "nats://127.0.0.1:" + port // agents rewrite loopback to the server host
		}
		time.Sleep(50 * time.Millisecond)
	}
	if o.natsAdvertise == "" {
		o.natsAdvertise = natsURL
	}
	var nc *natsx.Conn
	if natsURL != "" {
		nc, err = natsx.Connect(natsURL, "launchit-server", log)
		if err != nil {
			log.Warn("event bus not reachable yet", "err", err)
		}
	}

	var dk *docker.Client
	if !o.noDocker {
		if c, err := docker.New(env("DOCKER_HOST", "")); err == nil {
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if c.Ping(pctx) == nil {
				dk = c
			} else {
				log.Warn("no Docker engine on the control-plane host; image builds disabled")
			}
			cancel()
		}
	}

	stores := map[string]objstore.Store{}
	local, err := objstore.Open(ctx, "local", o.dataDir)
	if err != nil {
		return "", "", "", nil, err
	}
	stores["local"] = local
	snapDefault := "local"
	if o.snapshotStore != "" && o.snapshotStore != "local" {
		remote, err := objstore.Open(ctx, o.snapshotStore, o.dataDir)
		if err != nil {
			return "", "", "", nil, fmt.Errorf("snapshot store: %w", err)
		}
		stores[remote.Name()] = remote
		snapDefault = remote.Name()
		log.Info("volume snapshots go to object storage", "store", remote.Describe())
	}

	bus := &reconciler.Bus{Store: st, NC: nc, Log: log}
	rec := reconciler.New(st, bus, log)
	rec.LogRetention, rec.MetricRetention = o.logRetention, o.metricRetention
	elector := &reconciler.Elector{DB: st.DB, Log: log}
	if nc != nil {
		nc.Subscribe("reconcile", func(*natsx.Msg) {
			if elector.IsLeader() {
				rec.Kick()
			}
		})
	}
	go elector.Run(ctx, func(lctx context.Context) { rec.Run(lctx, 3*time.Second) })

	srv := api.New(api.Config{
		Store: st, Bus: bus, Reconciler: rec, Elector: elector, NC: nc, Docker: dk, Log: log,
		JoinToken: joinToken, NatsURL: o.natsAdvertise, DataDir: o.dataDir, Registry: o.registry,
		ContainerNet: o.containerNet, MeshNet: o.meshNet, DNSDomain: o.dnsDomain, ACMEResolver: o.acme, PublicMetrics: o.publicMetrics,
		SnapshotStores: stores, SnapshotStore: snapDefault, ProjectIsolation: o.isolation,
	})
	hs := &http.Server{Addr: o.listen, Handler: srv, ReadHeaderTimeout: 15 * time.Second}
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return "", "", "", nil, err
	}
	ch := make(chan error, 1)
	go func() { ch <- hs.Serve(ln) }()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		hs.Shutdown(sctx)
		cancel()
		if nc != nil {
			nc.Close()
		}
	}()
	publicURL = o.publicURL
	if publicURL == "" {
		_, port, _ := net.SplitHostPort(o.listen)
		publicURL = fmt.Sprintf("http://%s:%s", outboundIP(), port)
	}
	log.Info("control plane listening", "addr", o.listen, "url", publicURL, "version", version.Version)
	return adminToken, joinToken, publicURL, ch, nil
}

func runServer(args []string) {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	o := serverFlags(fs)
	parse(fs, args)
	log := logger(o.logLevel)
	ctx, cancel := signalContext()
	defer cancel()
	admin, join, url, done, err := startServer(ctx, o, log)
	if err != nil {
		fatal("%v", err)
	}
	fmt.Fprintf(os.Stderr, "\n  launchit control plane %s is up at %s\n", version.Version, url)
	if admin != "" {
		fmt.Fprintf(os.Stderr, "  log in:     launchit login --server %s --token %s\n", url, admin)
	}
	fmt.Fprintf(os.Stderr, "  add a node: launchit agent --server %s --join-token %s\n\n", url, join)
	select {
	case <-ctx.Done():
	case err := <-done:
		if err != nil && err != http.ErrServerClosed {
			fatal("%v", err)
		}
	}
}

func runMigrate(args []string) {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	db := fs.String("db", env("LAUNCHIT_DB", ""), "PostgreSQL DSN")
	parse(fs, args)
	ctx := context.Background()
	st, err := store.Open(ctx, *db)
	if err != nil {
		fatal("%v", err)
	}
	n, err := st.Migrate(ctx)
	if err != nil {
		fatal("%v", err)
	}
	v, _ := st.SchemaVersion(ctx)
	fmt.Printf("applied %d migration(s); schema version %d\n", n, v)
}

// ---- agent -------------------------------------------------------------------------

type agentOpts struct {
	server, token, name, address, listen, agentURL, dataDir, dockerHost, bindIP, helper, seaweed, seaweedMount, logLevel string
	labels                                                                                                               multi
	dns, wireguard                                                                                                       bool
	dnsPort                                                                                                              int
}

// agentFlags registers agent flags. A prefix renames the flags that clash
// with server flags (used by `launchit up`, which takes both).
func agentFlags(fs *flag.FlagSet, prefix ...string) *agentOpts {
	host, _ := os.Hostname()
	o := &agentOpts{}
	pfx := ""
	if len(prefix) > 0 {
		pfx = prefix[0]
	}
	n := func(name string) string {
		switch name {
		case "listen", "data-dir", "log-level", "join-token", "server":
			return pfx + name
		}
		return name
	}
	fs.StringVar(&o.server, n("server"), env("LAUNCHIT_SERVER", ""), "control-plane URL")
	fs.StringVar(&o.token, n("join-token"), env("LAUNCHIT_JOIN_TOKEN", ""), "cluster join token")
	fs.StringVar(&o.name, n("name"), env("LAUNCHIT_NODE_NAME", sanitizeName(host)), "node name")
	fs.StringVar(&o.address, n("address"), env("LAUNCHIT_NODE_ADDRESS", ""), "IP address peers and ingress use to reach this node (auto)")
	fs.StringVar(&o.listen, n("listen"), env("LAUNCHIT_AGENT_LISTEN", ":7070"), "agent API listen address")
	fs.StringVar(&o.agentURL, n("agent-url"), env("LAUNCHIT_AGENT_URL", ""), "advertised agent API URL (auto)")
	fs.StringVar(&o.dataDir, n("data-dir"), env("LAUNCHIT_AGENT_DATA_DIR", "/var/lib/launchit-agent"), "agent state directory")
	fs.StringVar(&o.dockerHost, n("docker-host"), env("DOCKER_HOST", ""), "Docker engine address")
	fs.StringVar(&o.bindIP, n("bind-ip"), env("LAUNCHIT_BIND_IP", "0.0.0.0"), "host IP for published container ports")
	fs.StringVar(&o.helper, n("helper-image"), env("LAUNCHIT_HELPER_IMAGE", "busybox:latest"), "image for snapshot helper containers")
	fs.StringVar(&o.seaweed, n("seaweedfs-driver"), env("LAUNCHIT_SEAWEEDFS_DRIVER", "seaweedfs"), "Docker volume plugin used for seaweedfs volumes")
	fs.StringVar(&o.seaweedMount, n("seaweedfs-mount"), env("LAUNCHIT_SEAWEEDFS_MOUNT", ""), "path where this node mounts the SeaweedFS filer (weed mount); used instead of a volume plugin")
	fs.StringVar(&o.logLevel, n("log-level"), env("LAUNCHIT_LOG_LEVEL", "info"), "debug|info|warn|error")
	fs.Var(&o.labels, n("label"), "node label key=value (repeatable), used by placement constraints")
	fs.BoolVar(&o.dns, n("dns"), envBool("LAUNCHIT_DNS", true), "run the internal DNS resolver")
	fs.IntVar(&o.dnsPort, n("dns-port"), 53, "internal DNS port on the container network gateway")
	fs.BoolVar(&o.wireguard, n("wireguard"), envBool("LAUNCHIT_WIREGUARD", true), "manage the WireGuard mesh")
	return o
}

func sanitizeName(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" || out[0] < 'a' || out[0] > 'z' {
		out = "node-" + out
	}
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	return out
}

func (o *agentOpts) config(log *slog.Logger) agent.Config {
	if o.address == "" {
		o.address = outboundIP()
	}
	if o.agentURL == "" {
		_, port, _ := net.SplitHostPort(o.listen)
		o.agentURL = fmt.Sprintf("http://%s:%s", o.address, port)
	}
	return agent.Config{
		ServerURL: o.server, JoinToken: o.token, Name: o.name, Address: o.address, Listen: o.listen, AgentURL: o.agentURL,
		DataDir: o.dataDir, DockerHost: o.dockerHost, Labels: kv(o.labels), DNS: o.dns, DNSPort: o.dnsPort, WireGuard: o.wireguard,
		BindIP: o.bindIP, HelperImage: o.helper, SeaweedDriver: o.seaweed, SeaweedMount: o.seaweedMount, Log: log,
	}
}

func runAgent(args []string) {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	o := agentFlags(fs)
	parse(fs, args)
	if o.server == "" || o.token == "" {
		fatal("--server and --join-token are required (see `launchit cluster` on the control plane)")
	}
	log := logger(o.logLevel).With("node", o.name)
	a, err := agent.New(o.config(log))
	if err != nil {
		fatal("%v", err)
	}
	ctx, cancel := signalContext()
	defer cancel()
	if err := a.Run(ctx); err != nil && ctx.Err() == nil {
		fatal("%v", err)
	}
}

// ---- ingress ---------------------------------------------------------------------------

func runIngress(args []string) {
	fs := flag.NewFlagSet("ingress", flag.ExitOnError)
	server := fs.String("server", env("LAUNCHIT_SERVER", ""), "control-plane URL")
	token := fs.String("join-token", env("LAUNCHIT_JOIN_TOKEN", ""), "cluster join token")
	listen := fs.String("listen", env("LAUNCHIT_INGRESS_LISTEN", ":80"), "HTTP listen address")
	level := fs.String("log-level", env("LAUNCHIT_LOG_LEVEL", "info"), "log level")
	tf := tlsFlags(fs, "")
	parse(fs, args)
	if *server == "" || *token == "" {
		fatal("--server and --join-token are required")
	}
	log := logger(*level).With("component", "ingress")
	ctx, cancel := signalContext()
	defer cancel()
	errc := make(chan error, 2)
	serveIngress(ctx, *server, *token, *listen, tf, log, errc)
	select {
	case <-ctx.Done():
	case err := <-errc:
		fatal("%v", err)
	}
}

type tlsOpts struct {
	listen, cert, key, acmeEmail, acmeDir, acmeCA *string
	redirect                                      *bool
}

// tlsFlags registers HTTPS flags (prefix is used by `up` to avoid clashes).
func tlsFlags(fs *flag.FlagSet, prefix string) *tlsOpts {
	return &tlsOpts{
		listen:    fs.String(prefix+"tls-listen", env("LAUNCHIT_TLS_LISTEN", ":443"), "HTTPS listen address (with --acme-email or --tls-cert)"),
		cert:      fs.String(prefix+"tls-cert", "", "static TLS certificate (e.g. a wildcard) instead of ACME"),
		key:       fs.String(prefix+"tls-key", "", "static TLS private key"),
		acmeEmail: fs.String(prefix+"acme-email", env("LAUNCHIT_ACME_EMAIL", ""), "enable automatic HTTPS (Let's Encrypt) with this contact email"),
		acmeDir:   fs.String(prefix+"acme-directory", env("LAUNCHIT_ACME_DIRECTORY", ""), "ACME directory URL (default: Let's Encrypt production)"),
		acmeCA:    fs.String(prefix+"acme-ca", env("LAUNCHIT_ACME_CA", ""), "extra CA bundle for the ACME directory (test CAs such as Pebble)"),
		redirect:  fs.Bool(prefix+"https-redirect", envBool("LAUNCHIT_HTTPS_REDIRECT", true), "redirect HTTP to HTTPS once a domain has a certificate"),
	}
}

// serveIngress starts the router and its HTTP (and optional HTTPS) listeners.
func serveIngress(ctx context.Context, server, token, listen string, tf *tlsOpts, log *slog.Logger, errc chan<- error) {
	router := ingress.New(server, token, log)
	go router.Run(ctx, 2*time.Second)
	httpHandler := http.Handler(router)
	var tlsCfg *tls.Config
	switch {
	case *tf.acmeEmail != "":
		router.Redirect = *tf.redirect
		_, router.HTTPSPort, _ = net.SplitHostPort(*tf.listen)
		tlsCfg, httpHandler = router.EnableACME(ingress.ACMEConfig{Email: *tf.acmeEmail, Directory: *tf.acmeDir, CAFile: *tf.acmeCA})
		router.StartACME(ctx)
		log.Info("automatic HTTPS enabled", "directory", firstNonEmpty(*tf.acmeDir, "Let's Encrypt"), "https", *tf.listen)
	case *tf.cert != "":
		c, err := tls.LoadX509KeyPair(*tf.cert, *tf.key)
		if err != nil {
			errc <- fmt.Errorf("TLS certificate: %w", err)
			return
		}
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{c}}
	}
	go func() {
		errc <- (&http.Server{Addr: listen, Handler: httpHandler, ReadHeaderTimeout: 15 * time.Second}).ListenAndServe()
	}()
	if tlsCfg != nil {
		go func() {
			s := &http.Server{Addr: *tf.listen, Handler: router, ReadHeaderTimeout: 15 * time.Second, TLSConfig: tlsCfg}
			errc <- s.ListenAndServeTLS("", "")
		}()
	}
	log.Info("ingress listening", "http", listen, "https", map[bool]string{true: *tf.listen, false: "off"}[tlsCfg != nil])
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
