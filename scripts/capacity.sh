#!/usr/bin/env bash
# Capacity and recovery measurements of the Go backend (G06.4, docs/development/testing.md).
#
#   bash scripts/capacity.sh            # target size: 1,000 users, 10,000 alerts, 1,000 markets
#   bash scripts/capacity.sh smoke      # 50 users, 500 alerts, 50 markets, about a minute
#
# Starts a throwaway PostgreSQL 17 and Redis 7 in resource-limited containers with unique names and
# random loopback ports, runs TestCapacityAndRecovery against them with synthetic data only, samples
# the containers' CPU and memory, writes the results under $CAPACITY_OUT (default
# ~/.cache/eve-capacity/<time>) and removes the containers. It never reads an env file, a
# deployment's database or a backup, and never talks to Discord or EVE.
#
# Settings (environment): ENGINE (podman or docker, auto), PG_IMAGE, REDIS_IMAGE, PG_CPUS (2),
# PG_MEMORY (2g), REDIS_CPUS (1), REDIS_MEMORY (512m), CAPACITY_USERS, CAPACITY_ALERTS_PER_USER,
# CAPACITY_MARKETS, CAPACITY_SCENARIO_MARKETS, CAPACITY_CFG ("KEY=VALUE,..." configuration
# overrides; unset means the shipped defaults). The test runs without -race: the race detector
# multiplies CPU and memory and would not describe the service.
set -u
cd "$(dirname "$0")/.."
root=$PWD

ENGINE=${ENGINE:-$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)}
PG_IMAGE=${PG_IMAGE:-docker.io/library/postgres:17}
REDIS_IMAGE=${REDIS_IMAGE:-docker.io/library/redis:7}
PG_CPUS=${PG_CPUS:-2}; PG_MEMORY=${PG_MEMORY:-2g}
REDIS_CPUS=${REDIS_CPUS:-1}; REDIS_MEMORY=${REDIS_MEMORY:-512m}

if [ "${1:-}" = smoke ]; then
  export CAPACITY_USERS=${CAPACITY_USERS:-50} CAPACITY_ALERTS_PER_USER=${CAPACITY_ALERTS_PER_USER:-10}
  export CAPACITY_MARKETS=${CAPACITY_MARKETS:-50} CAPACITY_SCENARIO_MARKETS=${CAPACITY_SCENARIO_MARKETS:-10}
fi

stamp=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${CAPACITY_OUT:-$HOME/.cache/eve-capacity/$stamp}
mkdir -p "$OUT"
case "$OUT" in /tmp/*|/dev/shm/*) echo "refusing a RAM-backed output directory: $OUT" >&2; exit 2 ;; esac

suffix="$$-$RANDOM"
pg_name="eve-cap-pg-$suffix"; redis_name="eve-cap-redis-$suffix"
free_port() { while :; do p=$((20000 + RANDOM % 30000)); (exec 3<>/dev/tcp/127.0.0.1/$p) 2>/dev/null || { echo $p; return; }; done; }
pg_port=$(free_port); redis_port=$(free_port)
pg_pass=$(head -c 18 /dev/urandom | od -An -tx1 | tr -d ' \n')
sampler=

cleanup() {
  [ -n "$sampler" ] && kill "$sampler" 2>/dev/null
  $ENGINE rm -f "$pg_name" "$redis_name" >/dev/null 2>&1
}
trap cleanup EXIT

echo "capacity: engine=$ENGINE output=$OUT"
$ENGINE run -d --name "$pg_name" --cpus "$PG_CPUS" --memory "$PG_MEMORY" -e POSTGRES_PASSWORD="$pg_pass" \
  -p "127.0.0.1:$pg_port:5432" "$PG_IMAGE" -c max_connections=300 >/dev/null || { echo "cannot start PostgreSQL" >&2; exit 1; }
$ENGINE run -d --name "$redis_name" --cpus "$REDIS_CPUS" --memory "$REDIS_MEMORY" \
  -p "127.0.0.1:$redis_port:6379" "$REDIS_IMAGE" >/dev/null || { echo "cannot start Redis" >&2; exit 1; }

ok=0
for _ in $(seq 1 60); do
  if $ENGINE exec "$pg_name" pg_isready -U postgres >/dev/null 2>&1 && $ENGINE exec "$redis_name" redis-cli ping >/dev/null 2>&1; then ok=1; break; fi
  sleep 1
done
[ $ok = 1 ] || { echo "the containers did not become ready" >&2; exit 1; }
sleep 2 # PostgreSQL restarts once during first initialisation

{ echo "# containers: PostgreSQL cpus=$PG_CPUS memory=$PG_MEMORY, Redis cpus=$REDIS_CPUS memory=$REDIS_MEMORY"
  echo "time_s,name,cpu_percent,memory_usage"; } > "$OUT/container-stats.csv"
(
  t0=$(date +%s)
  while :; do
    $ENGINE stats --no-stream --format '{{.Name}},{{.CPUPerc}},{{.MemUsage}}' "$pg_name" "$redis_name" 2>/dev/null \
      | sed "s/^/$(( $(date +%s) - t0 )),/" >> "$OUT/container-stats.csv"
    sleep 2
  done
) &
sampler=$!

{ echo "host_cpus=$(nproc)"; echo "load_start=$(cut -d' ' -f1-3 /proc/loadavg)"; free -m | awk 'NR==2{print "host_mem_total_mb="$2" available_mb="$7}'; } > "$OUT/host.txt"

export CAPACITY=1 CAPACITY_OUT="$OUT"
export TEST_POSTGRES_URL="postgres://postgres:$pg_pass@127.0.0.1:$pg_port/postgres?sslmode=disable"
export TEST_REDIS_URL="redis://127.0.0.1:$redis_port/0"
(cd "$root/backend" && go test -count=1 -timeout 180m -run '^TestCapacityAndRecovery$' -v ./internal/app/) 2>&1 | tee "$OUT/run.log"
status=${PIPESTATUS[0]}

echo "load_end=$(cut -d' ' -f1-3 /proc/loadavg)" >> "$OUT/host.txt"
kill "$sampler" 2>/dev/null; sampler=
# Peak CPU and memory of each container over the run.
awk -F, 'NR>2 { gsub(/%/,"",$3); split($4,m," / "); v=m[1]; u=v; gsub(/[0-9.]/,"",u); n=v+0;
  if (u=="GiB") n*=1024; else if (u=="kB"||u=="KiB") n/=1024; else if (u=="B") n/=1048576;
  if ($3+0>cpu[$2]) cpu[$2]=$3+0; if (n>mem[$2]) mem[$2]=n }
  END { for (k in cpu) printf "%s peak_cpu_percent=%.0f peak_memory_mib=%.0f\n", (k ~ /-pg-/ ? "postgres" : "redis"), cpu[k], mem[k] }' "$OUT/container-stats.csv" | sort > "$OUT/container-peaks.txt"
cat "$OUT/container-peaks.txt" "$OUT/host.txt"
echo "capacity: results in $OUT (exit status $status)"
exit "$status"
