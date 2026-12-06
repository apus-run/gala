#!/usr/bin/env bash
set -euo pipefail

usage() { echo "Usage: $0 [both|yes|no]"; }
if (( $# > 1 )); then usage >&2; exit 2; fi
case ${1:-both} in
  both) modes=(yes no) ;;
  yes|no) modes=("$1") ;;
  -h|--help) usage; exit 0 ;;
  *) usage >&2; exit 2 ;;
esac

cd "$(dirname "$0")/.."
command -v go >/dev/null
docker info >/dev/null
image='redis:7.2.6-alpine@sha256:311acd7daf1c5ed17a8d275a3e3711be8081dbb89765c3524829b62b91ce1868'
logs=$(mktemp -d "${TMPDIR:-/tmp}/layercache-redis-fault.XXXXXXXX")
run_id=$(basename "$logs" | tr '[:upper:]' '[:lower:]')
echo "Test logs: $logs"

network=
cleanup() {
  [[ -n $network ]] || return 0
  local ids id
  ids=$(docker ps -aq --filter "label=com.docker.compose.project=$project" \
    --filter 'label=gala.layercache.fault-fixture=true') || return 1
  for id in $ids; do
    docker rm -fv "$id" >/dev/null || return 1
  done
  docker network rm "$network" >/dev/null || return 1
  network=
}
trap 'status=$?; cleanup || status=1; exit "$status"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for coverage in "${modes[@]}"; do
  project="gala-layercache-fault-${run_id##*.}-$coverage"
  echo "Starting $project (cluster-require-full-coverage=$coverage)"
  network=$(docker network create --subnet 172.29.83.0/24 "$project")
  nodes=()
  for i in 1 2 3 4 5 6; do
    ip="172.29.83.$((10+i))"
    nodes+=("$ip:6379")
    # Keep both addresses stable when the test restarts or reconnects a node.
    docker run -d --name "$project-$i" --network "$network" --ip "$ip" \
      --label "com.docker.compose.project=$project" --label gala.layercache.fault-fixture=true \
      -p "127.0.0.1:$((26400+i)):6379" "$image" redis-server \
      --dir /data --protected-mode no --cluster-enabled yes --cluster-config-file nodes.conf \
      --cluster-announce-ip "$ip" --cluster-announce-port 6379 --cluster-announce-bus-port 16379 \
      --cluster-node-timeout 2000 --cluster-require-full-coverage "$coverage" \
      --appendonly yes --appendfsync always --save '' --repl-diskless-sync-delay 0 >/dev/null
  done
  docker exec "$project-1" timeout 30 sh -ec '
    for node do
      until [ "$(redis-cli -h "${node%:*}" PING)" = PONG ]; do sleep 1; done
    done' sh "${nodes[@]}"
  docker exec "$project-1" timeout 90 redis-cli --cluster create "${nodes[@]}" --cluster-replicas 1 --cluster-yes

  for protocol in 2 3; do
    log="$logs/coverage-$coverage-resp$protocol.log"
    LAYERCACHE_CLUSTER_FAULT_PROJECT="$project" go test -race -count=1 -v -timeout=5m \
      -run "^TestRedisClusterFaultIntegration$/^RESP${protocol}$" ./redisstore 2>&1 | tee "$log"
    # go test also exits zero when a filter matches nothing or a fixture skips.
    for marker in "cluster-require-full-coverage=$coverage" \
      'write=set lost_reply=false winner bytes and PEXPIRETIME=' 'write=set_many lost_reply=true winner bytes and PEXPIRETIME=' \
      'write=touch lost_reply=false winner bytes and PEXPIRETIME=' 'write=touch lost_reply=true winner bytes and PEXPIRETIME='; do
      if ! grep -Fq "$marker" "$log"; then
        echo "Missing '$marker' in $log" >&2
        exit 1
      fi
    done
  done
  cleanup
done
echo "Passed. Test logs: $logs"
