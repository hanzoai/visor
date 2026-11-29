#!/usr/bin/env bash
# Copyright 2026 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

runtime=${VISOR_RUNTIME:-runsc}
image=${VISOR_SMOKE_IMAGE:-busybox:1.37}
container=
peer=
network=

cleanup() {
    if [[ -n "$container" ]]; then docker rm -f "$container" >/dev/null || true; fi
    if [[ -n "$peer" ]]; then docker rm -f "$peer" >/dev/null || true; fi
    if [[ -n "$network" ]]; then docker network rm "$network" >/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
    printf 'FAIL %s\n' "$*" >&2
    exit 1
}

check_removed() {
    local id=$1 remaining
    remaining=$(docker ps -aq --no-trunc --filter "id=$id")
    [[ -z "$remaining" ]] || fail "container $id remains after removal"
}

check_case() {
    local name=$1 expected_status=$2 expected_output=$3 output status=0
    shift 3
    container=$(docker create --runtime "$runtime" "$@")
    output=$(timeout 20s docker start --attach "$container" 2>&1) || status=$?
    if [[ "$status" != "$expected_status" || "$output" != *"$expected_output"* ]]; then
        fail "$name (expected exit $expected_status, got $status): $output"
    fi
    [[ $(docker inspect --format '{{.State.Status}}' "$container") == exited ]] ||
        fail "$name: workload did not exit"
    docker rm "$container" >/dev/null
    check_removed "$container"
    container=
    printf 'PASS %s\n' "$name"
}

docker image inspect "$image" >/dev/null ||
    fail "image $image is missing locally. Run docker pull $image first"

# Linux SIGXCPU is signal 24. Require the startup marker so a runtime startup
# failure cannot satisfy the expected exit status.
check_case "CPU time limit" 152 "cpu-limit-ready" \
    --network none --ulimit cpu=1:2 "$image" sh -c '
        test "$(ulimit -t)" = 1 || exit 2
        echo cpu-limit-ready
        while :; do :; done
    '

# Doubling a string touches the memory. Run the same allocation with both a
# generous and a restrictive address-space limit to check the failure cause.
allocate='ulimit -v "$1" || exit 2
exec awk '\''BEGIN { s = "x"; for (i = 0; i < 25; i++) s = s s; print length(s) }'\'
check_case "memory allocation control" 0 "33554432" \
    --network none "$image" sh -c "$allocate" sh 262144
check_case "address-space limit" 1 "awk: out of memory" \
    --network none "$image" sh -c "$allocate" sh 32768

# A dedicated internal network provides a known-reachable peer without
# depending on external services or sending traffic outside the test.
network=$(docker network create --internal "visor-smoke-$$-$RANDOM")
peer=$(docker create --runtime "$runtime" --network "$network" "$image" sh -c '
    mkdir -p /www && echo visor-smoke-peer > /www/index.html &&
        exec httpd -f -p 8080 -h /www
')
docker start "$peer" >/dev/null
address=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$peer")
[[ -n "$address" ]] || fail "test peer has no IPv4 address"
url="http://$address:8080/"
check_case "networked peer control" 0 "visor-smoke-peer" \
    --network "$network" "$image" sh -c '
        for attempt in 1 2 3 4 5; do
            wget -Y off -q -T 1 -O - "$1" && exit 0
            sleep 1
        done
        exit 1
    ' sh "$url"
check_case "disabled egress to peer" 1 "Network is unreachable" \
    --network none "$image" wget -Y off -T 3 -O - "$url"

docker rm -f "$peer" >/dev/null
check_removed "$peer"
peer=
docker network rm "$network" >/dev/null
remaining_network=$(docker network ls -q --filter "id=$network")
[[ -z "$remaining_network" ]] || fail "test network remains after removal"
network=
printf 'PASS container and network teardown\n'
