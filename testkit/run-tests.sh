#!/usr/bin/env bash
# launchit local test kit — exercises a 3-node cluster inside Docker Desktop:
#   * WireGuard mesh, cross-node container traffic, internal DNS
#   * per-project network isolation (same node and across nodes)
#   * one-click databases (postgres, redis, mysql) reached from another node
#   * Postgres snapshot + restore, with snapshots stored in S3 (SeaweedFS)
#   * SeaweedFS volumes shared by replicas on different nodes
#   * automatic HTTPS via ACME (Pebble, Let's Encrypt's test CA)
#   * log and metric history
#
# Every in-cluster check runs inside launchit-managed containers, because
# network isolation (correctly) blocks containers launchit doesn't know.
#
# Usage:  ./run-tests.sh          (fresh cluster, run all tests, leave it running)
#         ./run-tests.sh down     (remove the cluster and its data)
# Results: testkit/results/results.txt (+ logs in testkit/results/)
set -u
cd "$(dirname "$0")"

if [ "${1:-}" = "down" ]; then
  docker compose down -v --remove-orphans
  exit 0
fi

RES=results
rm -rf "$RES"; mkdir -p "$RES"
LOG="$RES/results.txt"
FAILS=0; PASSES=0
say()  { echo "$*" | tee -a "$LOG"; }
step() { say ""; say "== $*"; }
pass() { PASSES=$((PASSES+1)); say "PASS  $*"; }
fail() { FAILS=$((FAILS+1)); say "FAIL  $*"; }
info() { say "      $*"; }
# wait_for SECONDS DESCRIPTION COMMAND... — retries until COMMAND succeeds
wait_for() {
  local limit=$1 desc=$2; shift 2
  local start=$SECONDS
  until "$@" >/dev/null 2>&1; do
    if [ $((SECONDS-start)) -ge "$limit" ]; then info "timed out after ${limit}s waiting for: $desc"; return 1; fi
    sleep 3
  done
  info "$desc (after $((SECONDS-start))s)"
}

say "launchit test kit — $(date)"
say "host: $(uname -sm), $(docker version --format 'Docker {{.Server.Version}}' 2>/dev/null)"

# ---- prerequisites ---------------------------------------------------------
docker info >/dev/null 2>&1 || { say "Docker is not running. Start Docker Desktop and retry."; exit 1; }
docker compose version >/dev/null 2>&1 || { say "docker compose v2 is required."; exit 1; }
case "$(uname -m)" in arm64|aarch64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac
BIN=../dist/launchit-linux-$ARCH
[ -f "$BIN" ] || { say "missing $BIN (run 'make dist' in the repo root)"; exit 1; }
cp "$BIN" ./launchit && chmod +x ./launchit
if [ ! -f .env ]; then
  printf 'JOIN_TOKEN=join_%s\nPOSTGRES_PASSWORD=%s\n' "$(openssl rand -hex 16)" "$(openssl rand -hex 12)" > .env
fi

# ---- helpers ----------------------------------------------------------------
lit() { docker compose exec -T server sh -c 'LAUNCHIT_SERVER=http://127.0.0.1:8080 LAUNCHIT_TOKEN=$(cat /data/admin-token) LAUNCHIT_CONFIG=/tmp/cli.json launchit "$@"' sh "$@"; }
node() { local n=$1; shift; docker compose exec -T "$n" "$@"; }
running() { lit apps -p "${3:-default}" | awk -v a="$1" -v n="$2" '$1==a && $3==n"/"n {ok=1} END{exit !ok}'; }
# inapp APP PROJECT CMD... — run CMD inside the app's (first) container
inapp() {
  local app=$1 proj=$2; shift 2
  local n cid
  n=$(lit ps "$app" -p "$proj" | awk 'NR==2 {print $3}' | tr -d '\r')
  [ -n "$n" ] || { echo "no container for $proj/$app"; return 1; }
  cid=$(node "$n" docker ps -q --filter "label=launchit.app=$app" --filter "label=launchit.project=$proj" | head -1 | tr -d '\r')
  node "$n" docker exec "$cid" "$@"
}
TOKEN=""
apipost() { curl -fsS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -X POST -d "$2" "http://localhost:8080$1"; }

# ---- bring up --------------------------------------------------------------
step "Starting a fresh cluster (first run pulls images; allow a few minutes)"
docker compose down -v --remove-orphans >/dev/null 2>&1
rm -f pebble-ca.pem
if ! docker compose up -d > "$RES/compose-up.log" 2>&1; then
  tail -5 "$RES/compose-up.log" | tee -a "$LOG"
  say ""; say "ABORTED: docker compose up failed (see results/compose-up.log); nothing else was tested."
  exit 1
fi
tail -3 "$RES/compose-up.log" | tee -a "$LOG"
# The ingress trusts Pebble's directory certificate; it loads this lazily.
wait_for 60 "Pebble CA copied" docker compose cp pebble:/test/certs/pebble.minica.pem ./pebble-ca.pem
wait_for 180 "control plane healthy" curl -fsS http://localhost:8080/healthz && pass "control plane is up" || fail "control plane did not start"
TOKEN=$(docker compose exec -T server cat /data/admin-token | tr -d '\r\n')
nodes_ready() { [ "$(lit nodes | awk '$2=="ready"' | wc -l | tr -d ' ')" -ge 3 ]; }
if wait_for 300 "3 nodes registered and ready" nodes_ready; then pass "3 nodes joined"; else fail "nodes did not all join"; fi
lit nodes | tee -a "$LOG"
lit cluster 2>/dev/null | grep -E "snapshot_store|project_isolation" | tee -a "$LOG"

# ---- WireGuard mesh & network policy ----------------------------------------------
step "WireGuard mesh and network policy"
for n in node1 node2 node3; do
  if wait_for 120 "$n mesh up" sh -c "docker compose exec -T $n wget -qO- http://127.0.0.1:7070/healthz | grep -q 'mesh up with 2 peer'"; then
    pass "$n: WireGuard mesh up with 2 peers"
  else
    fail "$n: mesh not up — $(node $n wget -qO- http://127.0.0.1:7070/healthz 2>&1 | tr -d '\r')"
  fi
done

# ---- apps, ingress, cross-node traffic, DNS ----------------------------------------
step "Deploy whoami x3 across nodes, plus client apps on node1"
lit db create whoami web --domain web.localhost --domain web.launchit.test | tee -a "$LOG"
lit scale web 3 >/dev/null
lit apps create tools --image busybox:latest --cmd "sleep 1000000" --memory 16 --place name=node1 >/dev/null
lit apps create pgc   --image postgres:16-alpine --cmd "sleep 1000000" --memory 32 --place name=node1 >/dev/null
lit apps create rdc   --image redis:7-alpine --cmd "sleep 1000000" --memory 16 --place name=node1 >/dev/null
lit apps create myc   --image mysql:8.4 --cmd "sleep 1000000" --memory 64 --place name=node1 >/dev/null
if wait_for 240 "web 3/3 ready" running web 3; then pass "web running 3/3"; else fail "web not ready"; fi
clients_running() { running tools 1 && running pgc 1 && running rdc 1 && running myc 1; }
wait_for 240 "client apps running" clients_running
lit ps web | tee -a "$LOG"
hosts=$(for i in 1 2 3 4 5 6 7 8 9; do curl -s -H 'Host: web.localhost' http://localhost:8000/ | grep '^Hostname:'; done | sort -u | wc -l | tr -d ' ')
[ "$hosts" -ge 3 ] && pass "ingress load-balances across $hosts replicas" || fail "ingress reached $hosts distinct replicas (want 3)"

info "from the tools app on node1 to web replicas on other nodes (WireGuard)"
remote_ips=$(lit ps web | awk 'NR>1 && $3!="node1" && $6 ~ /^10\./ {print $6}' | tr -d '\r')
local_ip=$(lit ps web | awk 'NR>1 && $3=="node1" && $6 ~ /^10\./ {print $6; exit}' | tr -d '\r')
[ -n "$remote_ips" ] || fail "no web replicas on node2/node3 to test against"
for ip in $remote_ips; do
  if out=$(inapp tools default wget -qO- -T 5 "http://$ip/" 2>&1) && echo "$out" | grep -q Hostname; then
    pass "tools(node1) -> $ip ($(echo "$out" | grep Hostname | tr -d '\r'))"
  else
    fail "tools(node1) -> $ip: $(echo "$out" | tail -1)"
  fi
done
node node1 wg show lit0 2>&1 | sed 's/private key.*/private key: (hidden)/' > "$RES/wireguard-node1.txt"
dns=$(inapp tools default nslookup web.default.internal 2>&1); echo "$dns" > "$RES/dns-lookup.txt"
n_ips=$(echo "$dns" | grep -c 'Address: 10\.')
[ "$n_ips" -ge 3 ] && pass "internal DNS: web.default.internal -> $n_ips addresses" || fail "internal DNS returned $n_ips addresses (want 3); see results/dns-lookup.txt"
if out=$(inapp tools default wget -qO- -T 5 http://web/ 2>&1) && echo "$out" | grep -q Hostname; then
  pass "internal DNS: short name 'web' works via the project search domain"
else fail "short name 'web': $(echo "$out" | tail -1)"; fi

# ---- per-project isolation --------------------------------------------------------------
step "Per-project network isolation"
lit projects create other >/dev/null
lit apps create intruder -p other --image busybox:latest --cmd "sleep 1000000" --memory 16 --place name=node1 >/dev/null
wait_for 180 "intruder running" running intruder 1 other
sleep 5 # let every node pick up the new policy
for n in node1 node2 node3; do
  st=$(node "$n" wget -qO- http://127.0.0.1:7070/healthz 2>/dev/null | sed -E 's/.*"network_policy":"([^"]*)".*/\1/')
  case "$st" in "isolation enforced:"*) pass "$n: $st" ;; *) fail "$n: network policy: $st" ;; esac
done
for ip in $local_ip $remote_ips; do
  if inapp intruder other wget -qO- -T 4 "http://$ip/" >/dev/null 2>&1; then
    fail "project 'other' reached default/web at $ip"
  else
    pass "project 'other' is blocked from default/web at $ip$( [ "$ip" = "$local_ip" ] && echo ' (same node)' || echo ' (other node)')"
  fi
done
if inapp intruder other nslookup web.default.internal 2>&1 | grep -q 'Address: 10\.'; then
  fail "project 'other' can resolve web.default.internal"
else pass "project 'other' cannot resolve default's service names"; fi

# ---- one-click databases --------------------------------------------------------
step "One-click databases (each queried from a client app on node1)"
conn_of() { awk '/connection URL:/ {print $3}'; }
lit db create postgres pg | tee "$RES/db-postgres.txt" | tee -a "$LOG"
lit db create redis cache | tee "$RES/db-redis.txt" | tee -a "$LOG"
lit db create mysql my | tee "$RES/db-mysql.txt" | tee -a "$LOG"
PG=$(conn_of < "$RES/db-postgres.txt" | tr -d '\r'); RD=$(conn_of < "$RES/db-redis.txt" | tr -d '\r'); MY=$(conn_of < "$RES/db-mysql.txt" | tr -d '\r')
pgq() { inapp pgc default psql "$PG" -tAc "$1" | tr -d '\r'; }

wait_for 240 "postgres ready" running pg 1
pg_ok() { pgq 'select 42' | grep -q 42; }
if wait_for 90 "psql works" pg_ok; then
  pass "postgres: SELECT 42 over $(echo "$PG" | sed 's#//[^@]*@#//***@#')"
else fail "postgres not reachable: $(pgq 'select 42' 2>&1 | tail -1)"; fi

wait_for 240 "redis ready" running cache 1
redis_ok() { inapp rdc default redis-cli --no-auth-warning -u "$RD" ping | grep -q PONG; }
if wait_for 60 "redis PING" redis_ok; then
  pass "redis: PING -> PONG"
else fail "redis not reachable: $(inapp rdc default redis-cli --no-auth-warning -u "$RD" ping 2>&1 | tail -1)"; fi

MYPW=$(echo "$MY" | sed -E 's#^mysql://root:([^@]*)@.*#\1#'); MYHOST=$(echo "$MY" | sed -E 's#.*@([^:]*):.*#\1#')
wait_for 360 "mysql ready" running my 1
mysql_ok() { inapp myc default mysql -h "$MYHOST" -uroot -p"$MYPW" -N -e 'select 42' app 2>/dev/null | grep -q 42; }
if wait_for 120 "mysql query" mysql_ok; then
  pass "mysql: SELECT 42"
else fail "mysql not reachable: $(inapp myc default mysql -h "$MYHOST" -uroot -p"$MYPW" -N -e 'select 42' app 2>&1 | tail -1)"; fi

# ---- snapshots in S3 ---------------------------------------------------------------
step "Postgres snapshot and restore (snapshots stored in S3)"
pgq "create table t(v int); insert into t values (1);" >/dev/null
lit snapshots pg-data create --note "one row" | tee -a "$LOG"
SNAP=$(lit snapshots pg-data | awk 'NR==2 {print $1}' | tr -d '\r')
store=$(lit snapshots pg-data | awk 'NR==2 {print $4}' | tr -d '\r')
[ "$store" = "s3" ] && pass "snapshot $SNAP is stored in S3" || fail "snapshot store is '$store' (want s3)"
if docker compose exec -T server wget -qO- "http://seaweed:8888/buckets/launchit-snapshots/kit/" 2>/dev/null | grep -q "$SNAP"; then
  pass "archive is in the SeaweedFS bucket (buckets/launchit-snapshots/kit/$SNAP.tar)"
else fail "archive not found in the S3 bucket"; fi
pgq "insert into t values (2);" >/dev/null
info "rows before restore: $(pgq 'select count(*) from t')"
lit snapshots pg-data restore "$SNAP" | tee -a "$LOG"
at_release() { lit apps | awk -v a="$1" -v r="$2" '$1==a && $3=="1/1" && $4==r {ok=1} END{exit !ok}'; }
wait_for 240 "pg redeployed on the restored volume" at_release pg v2
pg_up() { pgq 'select 1' | grep -q 1; }
wait_for 60 "psql after restore" pg_up
rows=$(pgq 'select count(*) from t')
[ "$rows" = "1" ] && pass "restore (downloaded from S3) brought the table back to 1 row" || fail "after restore the table has '$rows' rows (want 1)"

# ---- log & metric history ------------------------------------------------------------
step "Log and metric history"
sleep 4
hist=$(lit logs pg --since 30m 2>&1); echo "$hist" > "$RES/pg-log-history.txt"
if echo "$hist" | grep -q ' v1\]' && echo "$hist" | grep -q ' v2\]'; then
  pass "stored logs include the replaced v1 container and the current v2 ($(echo "$hist" | wc -l | tr -d ' ') lines)"
else fail "log history missing v1 or v2 lines (see results/pg-log-history.txt)"; fi
if lit logs pg --since 30m --grep "ready to accept connections" | grep -q "ready to accept"; then
  pass "log search (--grep) finds matching lines"
else fail "log search found nothing"; fi
metrics_ok() { lit stats web --history 1h | grep -q points; }
if wait_for 90 "a metric sample for web" metrics_ok; then
  pass "metric history: $(lit stats web --history 1h | head -1 | tr -d '\r')"
else fail "no metric history for web"; fi

# ---- SeaweedFS -------------------------------------------------------------------------
step "SeaweedFS shared volume"
for n in node1 node2 node3; do
  if node "$n" sh -c 'grep -q " /mnt/seaweed " /proc/mounts'; then pass "$n: SeaweedFS filer mounted"; else fail "$n: SeaweedFS not mounted (see results/compose.log)"; fi
done
lit volumes create shared --driver seaweedfs | tee -a "$LOG"
apipost /v1/projects/default/apps '{"name":"writer","image":"busybox:latest","replicas":3,"memory_mb":16,
  "cmd":["sh","-c","echo written-by-$LAUNCHIT_NODE > /data/$(hostname).txt; sleep 1000000"],
  "volumes":[{"volume":"shared","path":"/data"}]}' >/dev/null || fail "could not create writer app"
if wait_for 240 "writer 3/3 running" running writer 3; then pass "3 writers running"; else fail "writers not running"; fi
sleep 5
SHARED=$(lit volumes | awk '$1=="shared" {print $4}' | tr -d '\r')
files=$(node node2 sh -c "cat /mnt/seaweed/$SHARED/*.txt 2>/dev/null" | tr -d '\r')
echo "$files" > "$RES/seaweed-files.txt"
distinct=$(echo "$files" | grep -c written-by)
[ "$distinct" -ge 3 ] && pass "node2 sees files from all 3 writers: $(echo $files)" || fail "node2 sees $distinct writer files (want 3)"

# ---- automatic HTTPS ---------------------------------------------------------------------
step "Automatic HTTPS (ACME via Pebble)"
https_ok() { curl -sk --max-time 5 --resolve web.launchit.test:8443:127.0.0.1 https://web.launchit.test:8443/ | grep -q Hostname; }
if wait_for 180 "certificate issued and HTTPS serving" https_ok; then
  issuer=$(echo | openssl s_client -connect 127.0.0.1:8443 -servername web.launchit.test 2>/dev/null | openssl x509 -noout -issuer 2>/dev/null)
  case "$issuer" in *[Pp]ebble*) pass "HTTPS works with a certificate issued via ACME ($issuer)" ;; *) fail "unexpected certificate issuer: $issuer" ;; esac
else fail "HTTPS not working for web.launchit.test (see ingress logs in results/compose.log)"; fi
redir=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Host: web.launchit.test' http://localhost:8000/)
case "$redir" in "308 https://web.launchit.test"*) pass "HTTP redirects to HTTPS ($redir)" ;; *) fail "expected a 308 redirect to https, got: $redir" ;; esac
plain=$(curl -s -o /dev/null -w '%{http_code}' -H 'Host: web.localhost' http://localhost:8000/)
[ "$plain" = "200" ] && pass "domains without a certificate keep serving HTTP (web.localhost -> 200)" || fail "web.localhost over HTTP returned $plain"
docker compose exec -T postgres psql -U launchit -tAc "select count(*) from certs" >/dev/null 2>&1 \
  && info "shared certificate cache entries: $(docker compose exec -T postgres psql -U launchit -tAc 'select count(*) from certs' | tr -d '\r ')"

# ---- diagnostics -----------------------------------------------------------------------------
step "Collecting diagnostics"
lit nodes > "$RES/nodes.txt" 2>&1
lit apps > "$RES/apps.txt" 2>&1
lit events > "$RES/events.txt" 2>&1
for n in node1 node2 node3; do node "$n" wget -qO- http://127.0.0.1:7070/healthz > "$RES/agent-$n.json" 2>&1; done
docker compose logs --no-color > "$RES/compose.log" 2>&1
sed -i.bak -E 's/(lit_|join_)[0-9a-f]{20,}/\1<redacted>/g' "$RES"/*.txt "$RES"/*.log 2>/dev/null; rm -f "$RES"/*.bak

say ""
say "== Summary: $PASSES passed, $FAILS failed"
say "Results are in testkit/results/. The cluster is still running:"
echo "  dashboard  http://localhost:8080/#token=$TOKEN"
say "  ingress    curl -H 'Host: web.localhost' http://localhost:8000/"
say "  https      curl -k --resolve web.launchit.test:8443:127.0.0.1 https://web.launchit.test:8443/"
say "  remove it  ./run-tests.sh down"
[ "$FAILS" -eq 0 ]
