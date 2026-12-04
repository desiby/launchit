package cli

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/agent"
	"github.com/launchit/launchit/internal/docker"
	"github.com/launchit/launchit/internal/pg"
	"github.com/launchit/launchit/internal/store"
)

// runUp is the "cloud in 15 minutes" path: one command on one machine runs
// the control plane, a node agent and the ingress router, and starts
// PostgreSQL in a container if no database is given.
func runUp(args []string) {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	so := serverFlags(fs)
	ao := agentFlags(fs, "agent-")
	httpAddr := fs.String("http", env("LAUNCHIT_INGRESS_LISTEN", ":80"), "ingress HTTP listen address (empty to disable)")
	tf := tlsFlags(fs, "")
	home, _ := os.UserHomeDir()
	defData := filepath.Join(home, ".launchit")
	if os.Geteuid() == 0 {
		defData = "/var/lib/launchit"
	}
	fs.Lookup("data-dir").DefValue = defData
	fs.Lookup("data-dir").Value.Set(env("LAUNCHIT_DATA_DIR", defData))
	parse(fs, args)
	ao.dataDir = filepath.Join(so.dataDir, "agent")
	log := logger(so.logLevel)
	ctx, cancel := signalContext()
	defer cancel()

	if so.db == "" {
		dsn, err := ensurePostgres(ctx, so.dataDir)
		if err != nil {
			fatal("starting PostgreSQL: %v\n(pass --db to use an existing database)", err)
		}
		so.db = dsn
	}
	admin, join, _, done, err := startServer(ctx, so, log.With("component", "server"))
	if err != nil {
		fatal("%v", err)
	}
	_, port, _ := net.SplitHostPort(so.listen)
	local := "http://127.0.0.1:" + port
	ao.server, ao.token = local, join
	a, err := agent.New(ao.config(log.With("component", "agent", "node", ao.name)))
	if err != nil {
		fatal("%v", err)
	}
	go func() {
		if err := a.Run(ctx); err != nil && ctx.Err() == nil {
			fatal("node agent stopped: %v", err)
		}
	}()
	if *httpAddr != "" {
		ierr := make(chan error, 2)
		serveIngress(ctx, local, join, *httpAddr, tf, log.With("component", "ingress"), ierr)
		go func() {
			if err := <-ierr; err != nil {
				log.Warn("ingress listener stopped", "err", err)
			}
		}()
	}
	if admin != "" {
		c := &clientConfig{Server: local, Token: admin, Project: "default"}
		if err := c.save(); err == nil {
			log.Info("CLI configured", "file", configPath())
		}
	}
	pub := so.publicURL
	if pub == "" {
		pub = fmt.Sprintf("http://%s:%s", ao.address, port)
	}
	fmt.Fprintf(os.Stderr, `
  ┌──────────────────────────────────────────────────────────────┐
  │  launchit is up                                               │
  └──────────────────────────────────────────────────────────────┘
  dashboard   %s   (token: %s)
  ingress     %s
  deploy      launchit apps create hello --image nginx:alpine --port 80 --domain hello.localhost
  add nodes   launchit agent --server %s --join-token %s

`, pub, maskToken(admin), *httpAddr, pub, join)
	select {
	case <-ctx.Done():
	case err := <-done:
		if err != nil && err != http.ErrServerClosed {
			fatal("%v", err)
		}
	}
}

func maskToken(t string) string {
	if t == "" {
		return "see existing CLI config / data-dir/admin-token"
	}
	return t
}

// ensurePostgres runs postgres:16-alpine as "launchit-postgres" and returns its DSN.
func ensurePostgres(ctx context.Context, dataDir string) (string, error) {
	dk, err := docker.New(env("DOCKER_HOST", ""))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	pwFile := filepath.Join(dataDir, "postgres-password")
	pw := ""
	if b, err := os.ReadFile(pwFile); err == nil {
		pw = strings.TrimSpace(string(b))
	} else {
		pw = store.NewSecret()[:32]
		if err := os.WriteFile(pwFile, []byte(pw+"\n"), 0o600); err != nil {
			return "", err
		}
	}
	const name, port = "launchit-postgres", "55432"
	ci, err := dk.ContainerInspect(ctx, name)
	if err != nil {
		img := "postgres:16-alpine"
		fmt.Fprintf(os.Stderr, "starting PostgreSQL (%s) as container %s...\n", img, name)
		if err := dk.EnsureImage(ctx, img, nil); err != nil {
			return "", err
		}
		if _, err := dk.VolumeEnsure(ctx, "launchit-pgdata", "local", nil, nil); err != nil {
			return "", err
		}
		id, err := dk.ContainerCreate(ctx, name, &docker.ContainerConfig{
			Image: img,
			Env:   []string{"POSTGRES_USER=launchit", "POSTGRES_PASSWORD=" + pw, "POSTGRES_DB=launchit"},
			HostConfig: docker.HostConfig{
				RestartPolicy: docker.RestartPolicy{Name: "always"},
				PortBindings:  map[string][]docker.PortBinding{"5432/tcp": {{HostIP: "127.0.0.1", HostPort: port}}},
				Mounts:        []docker.Mount{{Type: "volume", Source: "launchit-pgdata", Target: "/var/lib/postgresql/data"}},
			},
			ExposedPorts: map[string]struct{}{"5432/tcp": {}},
			Labels:       map[string]string{"launchit.system": "postgres"},
		})
		if err != nil {
			return "", err
		}
		if err := dk.ContainerStart(ctx, id); err != nil {
			return "", err
		}
	} else if !ci.State.Running {
		dk.ContainerStart(ctx, ci.ID)
	}
	dsn := fmt.Sprintf("postgres://launchit:%s@127.0.0.1:%s/launchit?sslmode=disable", pw, port)
	for i := 0; i < 60; i++ {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := pg.Ping(cctx, dsn)
		cancel()
		if err == nil {
			return dsn, nil
		}
		time.Sleep(time.Second)
	}
	return "", fmt.Errorf("PostgreSQL did not become ready")
}
