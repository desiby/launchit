# launchit local test kit

Runs the checks the offline build sandbox could not, on a 3-node launchit
cluster inside Docker Desktop (macOS or Linux, Apple Silicon or Intel).

```sh
cd testkit
./run-tests.sh        # ~5–10 min on first run (image pulls)
./run-tests.sh down   # remove the cluster and all its data
```

What it starts: PostgreSQL, a SeaweedFS server, the launchit control plane,
the built-in ingress (http://localhost:8000) and three nodes. Each node is a
privileged Docker-in-Docker container with its own dockerd and launchit agent,
so nodes behave like separate hosts and talk over a real WireGuard mesh.

What it tests:

| Area | Check |
|---|---|
| Cluster | 3 nodes join; WireGuard mesh up on every node |
| Networking | whoami ×3 spread over nodes; ingress balances across them; a container on node1 reaches replicas on node2/node3 by IP over WireGuard; `web.default.internal` resolves to all 3 |
| Databases | one-click postgres, redis and mysql, each queried from node1 through internal DNS |
| Storage | Postgres snapshot → more writes → restore → data back to snapshot state |
| SeaweedFS | 3 replicas on different nodes write to one SeaweedFS volume; node2 sees all 3 files |

Results go to `testkit/results/results.txt`, with logs alongside (tokens are
redacted). The cluster stays up afterwards so you can explore the dashboard
link the script prints.

Needs: Docker Desktop running with ~4 GB of memory, and internet access for
image pulls (Docker Hub, Alpine packages).
