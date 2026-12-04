# launchit architecture

## Components

| Component | Package | Role |
|---|---|---|
| API server | `internal/api` | REST API for CLI and dashboard, agent protocol, git webhooks, Traefik provider, metrics, SSE events |
| Scheduler | `internal/scheduler` | Picks a node per container: filter (ready, labels, memory, volume pin), then score (spread replicas, then lowest memory utilisation) |
| Reconciler | `internal/reconciler` | Desired-state loop on the elected leader; plans container creation/retirement per app; detects dead nodes |
| Leader election | `internal/reconciler/leader.go` | Session-scoped `pg_try_advisory_lock`; the lock frees when the leader's connection dies |
| Store | `internal/store` + `internal/pg` | PostgreSQL schema, versioned migrations, queries, backup/restore; `internal/pg` is a thin buffered-result layer over pgx |
| Event bus | `internal/natsx` | nats.go client + embedded nats-server (or an external NATS cluster). Subjects: `app.created`, `app.scaled`, `deploy.started`, `deploy.finished`, `deploy.rollback`, `container.started`, `container.failed`, `node.joined`, `node.left`, `node.draining`, `build.*`, `snapshot.*`, `preview.created`, plus non-durable hints `reconcile`, `node.<id>.sync`, `mesh.changed` |
| Node agent | `internal/agent` | Registers the node, converges Docker onto its assignments, health-checks, reports state, serves logs, runs snapshot/restore, DNS and WireGuard |
| Internal DNS | `internal/dns` | Per-node UDP resolver on the container network gateway; answers `*.internal`, forwards the rest |
| WireGuard | `internal/wg` | X25519 keys, config rendering, `wg`/`ip` application, `DOCKER-USER` accept rule |
| Ingress | `internal/ingress` | Host-header reverse proxy, round-robin, passive failure marking, retry of bodiless requests on another backend; automatic HTTPS (ACME) with a certificate cache shared through the control plane |
| Object storage | `internal/objstore` | Snapshot archives on local disk or any S3-compatible store (SigV4, standard library only) |
| Network policy | `internal/agent/netpolicy.go` | Per-project isolation: iptables chains per node, NAT exemption on the mesh, DNS scoping |
| Log shipping | `internal/agent/logs.go` | Follows container logs and ships them to the control plane, resuming from a server-side cursor |
| Builder | `internal/builder` | Tar build contexts (`.dockerignore`), shallow git clones, webhook signature checks |
| Templates | `internal/templates` | One-click database/app catalogue |
| CLI | `internal/cli` | Cobra command tree (help, suggestions, shell completion); client commands and the `server`, `agent`, `ingress`, `up`, `migrate` daemons |
| Dashboard | `internal/dashboard` | Embedded single-page UI |

## Data model (PostgreSQL)

`projects` → `apps` → `releases` (immutable spec snapshots) and `containers`
(one row per desired container: app, release, node, slot, desired state, and
the agent's observed state, IP, host port, health, CPU/memory). Plus
`nodes`, `volumes` (driver, Docker volume name, generation, pinned node),
`snapshots`, `builds`, `users`, `tokens`, `memberships`, `events`,
`settings`, `schema_migrations`.

## Reconciliation and roll-outs

Every 3 s, or on a `reconcile` hint, the leader:

1. marks nodes without a heartbeat for 30 s `down` (`node.left`);
2. for each app, splits its active containers into *current* (current release
   on a ready node), *old* (older release or draining node) and *lost* (down node);
3. retires lost containers and extra current replicas;
4. **rolling** (default): surges one new container at a time and retires an
   old one only once a new one is ready, so serving capacity never drops below
   the replica count. A release that never becomes ready stalls the roll-out
   while the old release keeps serving, and the operator rolls back.
   **recreate** (used for stateful templates): retires old containers first;
5. places new containers with the scheduler and nudges the affected agents.

Agents converge every 3 s or on a nudge. Container creation runs
asynchronously (image pulls never stall heartbeats). Retired containers keep
serving for a 4 s drain window before being stopped, so routers notice first.
Readiness is an HTTP check on `health_path`, or a TCP connect on the port.

## Networking

* Node *n* owns container subnet `10.210.n.0/24` (bridge `lit-<node>`) and
  mesh IP `10.211.0.n` on WireGuard interface `lit0`. Each peer's AllowedIPs
  carry both, so container IPs route across hosts. Ranges are set with
  `--container-net` / `--mesh-net`.
* Containers get the aliases `<app>` and `<app>.<project>.internal`, and use
  the agent's DNS (on the gateway IP) through Docker's embedded resolver, so
  `<app>.<project>.internal` returns ready containers on every node and
  `<slot>.<app>.<project>.internal` returns one replica.
* On Docker 28+ the per-node network uses `gateway_mode_ipv4=nat-unprotected`,
  because Docker otherwise drops packets addressed to container IPs that arrive
  over another interface (the mesh). Without the kernel module, the agent falls
  back to `wireguard-go` if it is installed.
* Ingress routes Host → `node_address:host_port` of ready containers. Traefik
  users point the HTTP provider at `/v1/traefik` (with `--acme-resolver` for TLS);
  agents also add Traefik Docker labels.
* **Per-project isolation** (on by default, `--project-isolation`). Each agent
  installs an iptables chain, hooked first in `DOCKER-USER` and applied
  atomically with `iptables-restore`: a packet from a container jumps to its
  project's chain, which accepts only destinations in the same project;
  anything else between container addresses is dropped. Traffic to and from
  hosts, the ingress and the internet is unaffected. Mesh traffic between
  container subnets is exempt from masquerading so receiving nodes see the
  real source address, and bridge netfilter is enabled so same-node traffic
  is filtered too. DNS answers NXDOMAIN when a container asks for another
  project's names. Containers launchit doesn't manage get no access to
  launchit containers on that network.
* **HTTPS.** `launchit ingress --acme-email you@example.com` (or `up`)
  obtains certificates automatically for every domain attached to an app
  (Let's Encrypt by default; `--acme-directory` for others). Account keys,
  certificates and HTTP-01 tokens live in the control plane's database, so
  any ingress node can answer a challenge and all nodes share certificates.
  Certificates are fetched ahead of the first request; HTTP redirects to
  HTTPS only once a domain has a certificate. Names no public CA can issue
  for (`.localhost`, `.local`, `.internal`, `.home.arpa`, `.lan`, single
  labels, IPs) are never sent to the CA and stay on plain HTTP. Static certificates
  (`--tls-cert`) and Traefik remain options.

## Storage

Volumes are project-scoped. `local` volumes pin all replicas of apps mounting
them to the node where they were first used. `seaweedfs` volumes are not
pinned: each node mounts the SeaweedFS filer (`weed mount`) and the agent,
started with `--seaweedfs-mount /mnt/seaweed`, binds a per-volume directory
from it, so replicas on any node share the data. Without a mount the agent
falls back to a SeaweedFS Docker volume plugin (`--seaweedfs-driver`).

**Snapshot storage.** `--snapshot-store` is `local` (the server's data
directory) or `s3://bucket/prefix?endpoint=URL&region=R` for AWS S3, MinIO,
Cloudflare R2, SeaweedFS's S3 gateway and other S3-compatible stores
(credentials from `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`). With S3, any
control-plane replica can serve any snapshot. Each snapshot records its
backend, so changing the setting doesn't strand older snapshots.
`launchit snapshots VOL rm ID` deletes one; deleting a volume deletes its
archives.

**Snapshot:** the agent creates (but never starts) a helper container with the
volume at `/data`, streams `GET /archive?path=/data` to the control plane
which stores it in the snapshot backend. **Restore** writes the archive into a *new*
Docker volume generation (`…-g2`), points the volume at it, and creates a
new release for every app mounting it. The previous generation is kept.

## Observability and history

* **Logs.** Agents follow every container's output and ship it to the
  control plane in batches (`log_lines` table, default retention 72h,
  `--log-retention`). On restart an agent resumes from the newest stored
  line per container, so nothing is duplicated. `launchit logs APP` streams
  live; `--since 6h`, `--until`, `--grep TEXT` query history, including
  containers replaced by deploys. The dashboard has the same controls.
* **Metrics.** The leader records one sample per app per minute (running
  replicas, CPU, memory; default retention 14 days, `--metric-retention`).
  `launchit stats APP --history 24h` and the dashboard's charts show it.
  Prometheus `/metrics` remains for external monitoring.

## Security model

* Users authenticate with bearer tokens (stored as SHA-256 hashes).
  Roles: viewer (read), member (deploy/scale/config), owner (members), admin (cluster).
* Containers in different projects cannot reach each other (see Networking).
* Agents, the ingress and the embedded NATS broker authenticate with the
  cluster join token. Agent APIs only act on containers labelled for that node.
* Webhooks require an HMAC-SHA256 signature (`X-Hub-Signature-256`) or the
  per-app secret (`X-Gitlab-Token` / `?secret=`).
* Run the control plane behind TLS (Traefik or another proxy) on untrusted
  networks; the built-in listeners are plain HTTP.

## Roadmap status

Tested in two environments: (a) the build sandbox — two nodes on one Docker 29
host with PostgreSQL 16, no internet; (b) the local test kit (`testkit/`) on
Docker Desktop 29.5 for macOS arm64 — three isolated Docker-in-Docker nodes,
real image pulls. The kit now has 35 checks, covering isolation, S3
snapshots, HTTPS via Pebble and log/metric history as well; the latest run
passed 33, and the remaining 2 were fixed afterwards (see below).

| Phase | Item | Status |
|---|---|---|
| 0 | Docker integration, API server, PostgreSQL, CLI | Done, tested |
| 1 | Deploy, scaling, logs, dashboard | Done, tested |
| 2 | Node agents, scheduler, cluster-wide deploys | Done, tested (spread, drain, node failure, rejoin, agent restart adopts containers, placement labels) |
| 3 | WireGuard mesh | Done, tested on the kit: handshakes between 3 nodes, container-to-container traffic across nodes |
| 3 | Internal DNS, ingress | Done, tested (cluster-wide `<app>.<project>.internal` from any node; 0 failed requests in 5,106 during a rolling deploy) |
| 4 | Persistent volumes, snapshots | Done, tested (snapshot, restore and automatic redeploy, incl. a 47 MB Postgres data dir) |
| 4 | SeaweedFS | Done, tested on the kit: FUSE-mounted filer on each node, one volume shared by replicas on 3 nodes |
| 5 | Projects, IAM, quotas | Done, tested |
| 6 | Git deploys, preview environments, templates | Done, tested (signed webhooks, preview create/teardown; postgres, mysql and redis templates queried from another node) |
| 7 | HA control plane, rolling deploys, rollbacks, backups, upgrades | Done, tested (failover, rollback of a crashing release, backup/restore round-trip) |

Dependencies: pgx v5.8.0, nats.go v1.49.0, nats-server v2.11.12, Cobra
v1.10.2, fetched and checksum-verified on a developer machine and vendored;
the store integration test was validated on the earlier in-house driver and
passes on pgx; a cluster smoke test after the swap (rolling deploy under load:
0 failed requests in 4,181; live event stream; snapshot restore) passed.

Bugs found by the kit and fixed: Docker aliases shadowed cluster-wide DNS
(only same-node replicas were returned); the Redis template's connection URL
used an empty username that `redis-cli` rejects (now `default`). Docker
volume names now embed the volume id, and restores always target a fresh
volume, so a re-created project or reinstalled cluster can never pick up
data left behind by an older volume of the same name.

Still not covered: WireGuard between physically separate hosts (the kit's
nodes share one Docker Desktop VM and kernel), and the SeaweedFS Docker
volume-plugin mode (the FUSE-mount mode is the tested path).

### Known limitations / next steps

* Built-in ACME supports HTTP-01 and TLS-ALPN-01 (no wildcard certificates;
  use `--tls-cert` with a wildcard, or Traefik with DNS-01, for those).
* Log history lives in PostgreSQL, which suits small and medium clusters;
  very chatty apps should ship logs to a dedicated system (Loki, etc.).
* Embedded NATS is core pub/sub only; use an external NATS cluster for HA event delivery.
* Cross-project access is all-or-nothing; there is no per-service allow list yet.
* Volumes created before the volume-naming change keep their old Docker names;
  deleting one may leave older generations behind in Docker.
