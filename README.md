# launchit

A lightweight, open-source, self-hosted cloud built on Docker containers:
OpenStack's openness with Heroku's simplicity. One Go binary runs the control
plane, the node agent, the ingress router and the CLI.

```
launchit up                                   # single node: server + agent + ingress (+ PostgreSQL in Docker)
launchit apps create web --image nginx:alpine --port 80 --replicas 3 --domain web.example.com
launchit deploy                               # build the current directory's Dockerfile and roll it out
launchit logs web -f
launchit scale web 5
launchit rollback web
```

## Features

| | |
|---|---|
| **Deploy** | images or source (`launchit deploy` uploads a build context), git repos with push-to-deploy webhooks (GitHub, Gitea, GitLab) |
| **Releases** | every deploy or config change is an immutable release; rolling deploys gated on health checks; one-command rollback |
| **Scale** | replicas spread across nodes; placement labels; memory-aware scheduling; node drain; automatic rescheduling when a node dies |
| **Networking** | built-in Host-based ingress with automatic HTTPS (Let's Encrypt), or Traefik via the `/v1/traefik` provider; internal DNS (`<app>.<project>.internal`); WireGuard mesh between nodes; per-project network isolation |
| **Storage** | persistent volumes (local or SeaweedFS), snapshots on local disk or S3-compatible storage, restore into a new volume generation with automatic redeploy |
| **Preview environments** | pushes to non-main branches create `<app>-<branch>` apps on `<branch>.<domain>`; deleting the branch tears them down |
| **One-click services** | postgres, mysql, mariadb, redis, mongodb, minio, nginx, whoami, uptime-kuma, with generated credentials and connection URL |
| **Multi-tenancy** | projects, users, API tokens, owner/member/viewer roles, quotas on apps/containers/memory |
| **Observability** | live and stored logs across replicas (search, time ranges, survive redeploys), CPU/memory history per app, event log + live stream (SSE / NATS), Prometheus `/metrics`, web dashboard |
| **Operations** | HA control plane (any number of servers; Postgres advisory-lock leader election), JSON backup/restore, versioned migrations, agent/server version handshake |

## Install

Requirements: Linux, Docker Engine, systemd. For multi-node container
networking add `wireguard-tools` and `iproute2`; for git deploys add `git`.

```sh
make build                       # or download a release binary into bin/
sudo deploy/install.sh server    # PostgreSQL + control plane + agent + ingress
# on each extra node:
sudo LAUNCHIT_SERVER=http://<server>:8080 LAUNCHIT_JOIN_TOKEN=<token> deploy/install.sh agent
```

Or run it in the foreground on one machine: `sudo launchit up`
(pass `--db postgres://...` to use an existing database).

## Architecture

```
            CLI / dashboard / git webhooks
                        │ HTTPS (REST)
   ┌────────────────────▼─────────────────────┐
   │ control plane (launchit server) × N      │
   │  API · scheduler · reconciler (leader)   │──── PostgreSQL (desired + observed state)
   │  embedded NATS broker (or external NATS) │
   └───────┬───────────────────────▲──────────┘
  assignments / sync hints   heartbeats + container reports
   ┌───────▼───────────────────────┴──────────┐
   │ node (launchit agent)                     │
   │  Docker Engine · health checks · DNS      │
   │  WireGuard lit0 · snapshot helper         │
   └───────────────────────────────────────────┘
        ingress (launchit ingress or Traefik) routes Host → node:port
```

See [docs/architecture.md](docs/architecture.md) for the data model, the
reconciliation and rollout algorithm, networking and storage design, and
the status of each roadmap phase.

## Design notes

* **Small, standard dependencies.** pgx (PostgreSQL), nats.go plus an embedded
  nats-server (event bus) and Cobra (CLI). The Docker Engine API client, DNS
  server and WireGuard key handling are small in-house packages on the
  standard library. Dependencies are pinned to releases that support Go 1.24
  and can be vendored for offline builds (`scripts/vendor-deps.sh`).
* **Postgres is the source of truth.** NATS carries events and "sync now"
  hints; if the bus is down, agents fall back to polling every 3 seconds.
* **Images built on the control plane** reach other nodes either through a
  registry (`--registry`) or, with no registry, streamed from the server
  (`docker save` → `docker load`).

## CLI reference

Run `launchit help`. Most commands take `-p PROJECT`.

## Apps hosted here

* [apps/agentdesk](apps/agentdesk): AI workspace for football agents (players, transfer-window copilot, deal room, compliance autopilot). Its own Go module; deploy with `launchit deploy agentdesk --dir apps/agentdesk`.

## Development

```sh
make vet test
LAUNCHIT_TEST_DSN=postgres://launchit:launchit@127.0.0.1:5432/launchit?sslmode=disable go test ./internal/pg
```

License: Apache-2.0
