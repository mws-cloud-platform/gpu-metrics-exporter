#!/usr/bin/env bash
# Single-quoted command strings are intentionally expanded by the guest shell.
# shellcheck disable=SC2016
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$ROOT"

VERSION_DATE=${VERSION_DATE:-$(date +%Y.%m.%d)}
OLD_VERSION=${OLD_VERSION:-${VERSION_DATE}-101}
NEW_VERSION=${NEW_VERSION:-${VERSION_DATE}-102}
GUEST_CID=${GUEST_CID:-104}
SSH_PORT=${SSH_PORT:-2223}
RUNNER_PLATFORM=${RUNNER_PLATFORM:-linux/arm64}
KEEP_E2E=${KEEP_E2E:-0}
HOST_CONTAINER=gpu-metrics-e2e-host
RUNNER_CONTAINER=gpu-metrics-e2e-runner
HOST_IMAGE=gpu-metrics-e2e-host
RUNNER_IMAGE=gpu-metrics-e2e-runner

log() {
    printf '\n==> %s\n' "$*"
}

fail() {
    printf 'error: %s\n' "$*" >&2
    exit 1
}

for command in docker curl ssh-keygen make awk; do
    command -v "$command" >/dev/null 2>&1 || fail "required command not found: $command"
done
docker info >/dev/null 2>&1 || fail "Docker is not running"
for container in "$HOST_CONTAINER" "$RUNNER_CONTAINER"; do
    if docker container inspect "$container" >/dev/null 2>&1; then
        fail "container $container already exists; remove it before running this test"
    fi
done
for version in "$OLD_VERSION" "$NEW_VERSION"; do
    for package in gpu-metrics-exporter gpu-metrics-receiver; do
        path="dist/${package}_${version}_amd64.deb"
        [[ ! -e "$path" ]] || fail "$path already exists; use different OLD_VERSION/NEW_VERSION values"
    done
done
[[ "$OLD_VERSION" != "$NEW_VERSION" ]] || fail "OLD_VERSION and NEW_VERSION must differ"

WORK_DIR=$(mktemp -d "$ROOT/.vm-e2e.script.XXXXXX")
CONTAINERS_STARTED=0
HAD_EXPORTER=0
HAD_RECEIVER=0
[[ ! -f bin/gpu-metrics-exporter ]] || HAD_EXPORTER=1
[[ ! -f bin/gpu-metrics-receiver ]] || HAD_RECEIVER=1
mkdir -p "$WORK_DIR/original-bin"
[[ "$HAD_EXPORTER" != 1 ]] || cp -p bin/gpu-metrics-exporter "$WORK_DIR/original-bin/"
[[ "$HAD_RECEIVER" != 1 ]] || cp -p bin/gpu-metrics-receiver "$WORK_DIR/original-bin/"

cleanup() {
    status=$?
    trap - EXIT
    if [[ "$status" != 0 && "$CONTAINERS_STARTED" == 1 ]]; then
        printf '\nReceiver logs:\n' >&2
        docker logs --tail 100 "$HOST_CONTAINER" >&2 || true
        printf '\nGuest console:\n' >&2
        docker exec "$RUNNER_CONTAINER" tail -100 /e2e/guest-console.log >&2 || true
    fi
    if [[ "$KEEP_E2E" == 1 ]]; then
        printf 'Keeping E2E resources; work dir: %s\n' "$WORK_DIR" >&2
        exit "$status"
    fi
    if [[ "$CONTAINERS_STARTED" == 1 ]]; then
        docker rm -f "$RUNNER_CONTAINER" "$HOST_CONTAINER" >/dev/null 2>&1 || true
    fi
    if [[ "$HAD_EXPORTER" == 1 ]]; then
        cp -p "$WORK_DIR/original-bin/gpu-metrics-exporter" bin/gpu-metrics-exporter 2>/dev/null || true
    else
        rm -f bin/gpu-metrics-exporter
    fi
    if [[ "$HAD_RECEIVER" == 1 ]]; then
        cp -p "$WORK_DIR/original-bin/gpu-metrics-receiver" bin/gpu-metrics-receiver 2>/dev/null || true
    else
        rm -f bin/gpu-metrics-receiver
    fi
    for version in "$OLD_VERSION" "$NEW_VERSION"; do
        rm -f "dist/gpu-metrics-exporter_${version}_amd64.deb" "dist/gpu-metrics-receiver_${version}_amd64.deb"
    done
    rm -rf "$WORK_DIR"
    exit "$status"
}
trap cleanup EXIT

sha256_file() {
    if command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        sha256sum "$1" | awk '{print $1}'
    fi
}

ensure_amd64() {
    if ! docker run --rm --platform linux/amd64 ubuntu:22.04 uname -m >/dev/null 2>&1; then
        docker run --privileged --rm tonistiigi/binfmt --install amd64
    fi
    [[ "$(docker run --rm --platform linux/amd64 ubuntu:22.04 uname -m)" == x86_64 ]] || fail "amd64 emulation is unavailable"
}

wait_for_systemd() {
    container=$1
    for _ in $(seq 1 60); do
        status=$(docker exec "$container" systemctl is-system-running 2>/dev/null || true)
        case "$status" in
            running|degraded) return 0 ;;
        esac
        sleep 2
    done
    return 1
}

wait_for_host() {
    # Docker Desktop can race amd64 emulation with the container's first boot.
    for round in 1 2; do
        ensure_amd64
        if wait_for_systemd "$HOST_CONTAINER" && docker exec "$HOST_CONTAINER" systemctl is-active systemd-journald >/dev/null; then
            return 0
        fi
        if [[ "$round" == 1 ]]; then
            docker restart "$HOST_CONTAINER" >/dev/null || true
        fi
    done
    return 1
}

ssh_guest() {
    docker exec "$RUNNER_CONTAINER" ssh -i /e2e/ssh_key \
        -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
        -o ConnectTimeout=3 -p "$SSH_PORT" ubuntu@127.0.0.1 "$@"
}

scp_guest() {
    docker exec "$RUNNER_CONTAINER" scp -i /e2e/ssh_key \
        -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
        -P "$SSH_PORT" "$@" ubuntu@127.0.0.1:/tmp/
}

count_metrics() {
    since=$1
    instance_id=$2
    docker exec "$HOST_CONTAINER" sh -c "journalctl -u gpu-metrics-receiver --since '@$since' -o cat | awk '/\"component\":\"gpu-metrics-consumer\"/ && /$instance_id/ {n++} END {print n+0}'"
}

log "Checking amd64 emulation"
ensure_amd64

log "Building packages $OLD_VERSION and $NEW_VERSION from the working tree"
make deb VERSION="$OLD_VERSION"
cp "dist/gpu-metrics-exporter_${OLD_VERSION}_amd64.deb" "$WORK_DIR/"
make deb VERSION="$NEW_VERSION"
cp "dist/gpu-metrics-exporter_${NEW_VERSION}_amd64.deb" "dist/gpu-metrics-receiver_${NEW_VERSION}_amd64.deb" "$WORK_DIR/"

log "Building the Ubuntu host, native QEMU runner and load client"
docker build --platform linux/amd64 -t "$HOST_IMAGE" -f tests/e2e/Dockerfile tests/e2e
docker build --platform "$RUNNER_PLATFORM" -t "$RUNNER_IMAGE" -f tests/e2e/Dockerfile tests/e2e
docker build --platform linux/amd64 -f docker/Dockerfile --target builder -t gpu-metrics-exporter-builder-test .
docker run --rm --platform linux/amd64 -v "$ROOT":/src -v "$WORK_DIR":/e2e -w /src \
    -e CGO_ENABLED=0 gpu-metrics-exporter-builder-test \
    go build -o /e2e/vsock-load tests/e2e/vsock_load.go

log "Downloading and verifying Ubuntu 22.04 amd64"
curl --fail --location --retry 3 --output "$WORK_DIR/jammy-server-cloudimg-amd64.img" \
    https://cloud-images.ubuntu.com/jammy/current/jammy-server-cloudimg-amd64.img
curl --fail --location --retry 3 --output "$WORK_DIR/SHA256SUMS" \
    https://cloud-images.ubuntu.com/jammy/current/SHA256SUMS
expected=$(awk '/\*jammy-server-cloudimg-amd64.img$/ {print $1}' "$WORK_DIR/SHA256SUMS")
[[ -n "$expected" ]] || fail "Ubuntu SHA256SUMS has no cloud image entry"
[[ "$(sha256_file "$WORK_DIR/jammy-server-cloudimg-amd64.img")" == "$expected" ]] || fail "Ubuntu cloud image checksum mismatch"

log "Preparing cloud-init and the test environments"
ssh-keygen -q -t ed25519 -N '' -C gpu-metrics-e2e -f "$WORK_DIR/ssh_key"
public_key=$(cat "$WORK_DIR/ssh_key.pub")
cat >"$WORK_DIR/user-data" <<EOF
#cloud-config
hostname: gpu-exporter-guest
manage_etc_hosts: true
users:
  - name: ubuntu
    groups: sudo
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: true
    ssh_authorized_keys:
      - $public_key
ssh_pwauth: false
package_update: false
EOF
cat >"$WORK_DIR/meta-data" <<EOF
instance-id: gpu-metrics-e2e-guest-001
local-hostname: gpu-exporter-guest
EOF
cat >"$WORK_DIR/receiver-override.conf" <<EOF
[Service]
ExecStart=
ExecStart=/usr/local/bin/gpu-metrics-receiver -listenPort 9999 -logLevel debug
Environment=GPU_METRICS_RECEIVER_EXPORTER_DEB=/e2e/gpu-metrics-exporter_${NEW_VERSION}_amd64.deb
EOF

log "Rechecking amd64 emulation before starting containers"
ensure_amd64
CONTAINERS_STARTED=1
docker run -d --name "$HOST_CONTAINER" --platform linux/amd64 --privileged --cgroupns=private \
    --stop-timeout 120 -v "$WORK_DIR":/e2e "$HOST_IMAGE" >/dev/null
docker run -d --name "$RUNNER_CONTAINER" --platform "$RUNNER_PLATFORM" --privileged --cgroupns=private \
    --stop-timeout 120 -v "$WORK_DIR":/e2e "$RUNNER_IMAGE" >/dev/null
wait_for_host || fail "host systemd/journald did not start"
wait_for_systemd "$RUNNER_CONTAINER" || fail "runner systemd did not start"

docker exec "$HOST_CONTAINER" sh -c 'set -eu; mkdir -p /etc/systemd/system/gpu-metrics-receiver.service.d; cp /e2e/receiver-override.conf /etc/systemd/system/gpu-metrics-receiver.service.d/override.conf'
docker exec "$HOST_CONTAINER" dpkg -i "/e2e/gpu-metrics-receiver_${NEW_VERSION}_amd64.deb"
docker exec "$HOST_CONTAINER" systemctl daemon-reload
docker exec "$HOST_CONTAINER" systemctl restart gpu-metrics-receiver
[[ "$(docker exec "$HOST_CONTAINER" systemctl is-active gpu-metrics-receiver)" == active ]] || fail "receiver is not active"
[[ "$(docker exec "$HOST_CONTAINER" /usr/local/bin/gpu-metrics-receiver -version)" == "version: $NEW_VERSION" ]] || fail "receiver has the wrong version"

log "Starting Ubuntu guest CID $GUEST_CID with vhost-vsock-pci"
docker exec "$RUNNER_CONTAINER" sh -c "set -eu; qemu-img create -f qcow2 -F qcow2 -b /e2e/jammy-server-cloudimg-amd64.img /e2e/guest.qcow2 8G; cloud-localds /e2e/seed.iso /e2e/user-data /e2e/meta-data; qemu-system-x86_64 -machine pc,accel=tcg -smp 2 -m 1024 -drive if=virtio,file=/e2e/guest.qcow2,format=qcow2 -drive if=virtio,file=/e2e/seed.iso,format=raw,readonly=on -netdev user,id=net0,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22 -device virtio-net-pci,netdev=net0 -device vhost-vsock-pci,guest-cid=${GUEST_CID} -display none -serial file:/e2e/guest-console.log -monitor none -daemonize -pidfile /e2e/guest-qemu.pid"
ssh_ready=0
for _ in $(seq 1 100); do
    if ssh_guest true 2>/dev/null; then
        ssh_ready=1
        break
    fi
    sleep 3
done
[[ "$ssh_ready" == 1 ]] || fail "guest SSH did not become ready"
ssh_guest 'cloud-init status --wait; test "$(uname -m)" = x86_64; systemctl is-system-running --wait || true; test -c /dev/vsock'

log "Installing exporter $OLD_VERSION in the guest"
scp_guest "/e2e/gpu-metrics-exporter_${OLD_VERSION}_amd64.deb" /e2e/vsock-load
ssh_guest "set -eu; sudo dpkg -i /tmp/gpu-metrics-exporter_${OLD_VERSION}_amd64.deb; test -f /var/lib/gpu-metrics-exporter/update-metrics.json; test ! -s /var/lib/gpu-metrics-exporter/update-metrics.json; sudo systemctl disable --now gpu-metrics-exporter-update.timer; sudo systemctl is-active gpu-metrics-exporter; sudo systemctl is-enabled gpu-metrics-exporter; /usr/local/bin/gpu-metrics-exporter -version"
check=$(ssh_guest 'sudo gpu-metrics-exporter update -check')
printf '%s\n' "$check"
case "$check" in
    *"update available: $OLD_VERSION -> $NEW_VERSION"*) ;;
    *) fail "update -check did not find the expected update" ;;
esac

log "Updating the running exporter over AF_VSOCK"
ssh_guest 'sudo gpu-metrics-exporter update'
ssh_guest 'set -eu; sudo systemctl is-active gpu-metrics-exporter; sudo systemctl is-enabled gpu-metrics-exporter; test "$(systemctl is-enabled gpu-metrics-exporter-update.timer || true)" = disabled'
running_version=$(ssh_guest 'pid=$(systemctl show -p MainPID --value gpu-metrics-exporter); test "$pid" -gt 0; sudo "/proc/$pid/exe" -version')
[[ "$running_version" == "version: $NEW_VERSION" ]] || fail "running exporter has version $running_version, want $NEW_VERSION"
expected=$(docker exec "$HOST_CONTAINER" sh -c "rm -rf /tmp/e2e-new-exporter; dpkg-deb -x /e2e/gpu-metrics-exporter_${NEW_VERSION}_amd64.deb /tmp/e2e-new-exporter; sha256sum /tmp/e2e-new-exporter/usr/local/bin/gpu-metrics-exporter | awk '{print \$1}'")
actual=$(ssh_guest "sha256sum /usr/local/bin/gpu-metrics-exporter | awk '{print \$1}'")
[[ "$actual" == "$expected" ]] || fail "installed exporter digest differs from the host package"
check=$(ssh_guest 'sudo gpu-metrics-exporter update -check')
printf '%s\n' "$check"
case "$check" in
    *"already up to date"*) ;;
    *) fail "updated guest does not report already up to date" ;;
esac

log "Waiting for metrics from the updated process"
metrics_found=0
for _ in $(seq 1 60); do
    if docker exec "$HOST_CONTAINER" sh -c "journalctl -u gpu-metrics-receiver -o cat | awk '/\"component\":\"gpu-metrics-consumer\"/ && /gpu-metrics-e2e-guest-001/ && /$NEW_VERSION/ {ok=1} END {exit !ok}'"; then
        metrics_found=1
        break
    fi
    sleep 2
done
[[ "$metrics_found" == 1 ]] || fail "receiver did not accept metrics from the updated exporter"
docker exec -e NEW_VERSION="$NEW_VERSION" "$HOST_CONTAINER" python3 -c '
import json, os, subprocess
entries = subprocess.check_output(["journalctl", "-u", "gpu-metrics-receiver", "-o", "cat"], text=True).splitlines()
for line in entries:
    try:
        entry = json.loads(line)
    except json.JSONDecodeError:
        continue
    if entry.get("component") != "gpu-metrics-consumer":
        continue
    metrics = entry.get("metrics", {})
    info = metrics.get("exporter_info", {})
    update = metrics.get("update_info", {})
    if metrics.get("source", {}).get("instance_id") != "gpu-metrics-e2e-guest-001" or info.get("version") != os.environ["NEW_VERSION"]:
        continue
    assert info["uptime_seconds"] > 0, info
    assert update["version_check_attempts_total"] == 3, update
    assert update["update_attempts_total"] == 1, update
    assert update["download_attempts_total"] == 1, update
    assert update["install_attempts_total"] == 1, update
    assert update["update_errors_total"] == 0, update
    assert update["download_errors_total"] == 0, update
    assert update["install_errors_total"] == 0, update
    assert update["last_host_version"] == os.environ["NEW_VERSION"], update
    assert update["last_update_version"] == os.environ["NEW_VERSION"], update
    break
else:
    raise SystemExit("no payload with update telemetry and uptime from the updated exporter")
'
ssh_guest 'sudo systemctl stop gpu-metrics-exporter'

log "Flooding metrics from CID $GUEST_CID"
since=$(docker exec "$HOST_CONTAINER" date +%s)
ssh_guest '/tmp/vsock-load -mode metrics -requests 80 -workers 4 -id rate-limit-e2e'
sleep 2
accepted=$(count_metrics "$since" rate-limit-e2e)
printf 'Receiver accepted %s of 80 metrics frames\n' "$accepted"
[[ "$accepted" -gt 0 && "$accepted" -lt 80 ]] || fail "metrics rate limit did not bound accepted frames"
sleep 2
since=$(docker exec "$HOST_CONTAINER" date +%s)
ssh_guest '/tmp/vsock-load -mode metrics -requests 1 -workers 1 -id rate-limit-recovery'
sleep 1
[[ "$(count_metrics "$since" rate-limit-recovery)" == 1 ]] || fail "metrics did not recover after token refill"

log "Flooding GET_VERSION from CID $GUEST_CID"
update_flood=$(ssh_guest '/tmp/vsock-load -mode update -requests 256 -workers 4')
printf '%s\n' "$update_flood"
case "$update_flood" in
    *"rate_limited="[1-9]*) ;;
    *) fail "update rate limit was not reached" ;;
esac
case "$update_flood" in
    *"errors=0"*) ;;
    *) fail "update flood produced unexpected transport errors" ;;
esac
sleep 2
check=$(ssh_guest 'sudo gpu-metrics-exporter update -check')
case "$check" in
    *"already up to date"*) ;;
    *) fail "update path did not recover after token refill" ;;
esac
ssh_guest 'sudo systemctl start gpu-metrics-exporter; sudo systemctl is-active gpu-metrics-exporter; sudo systemctl is-enabled gpu-metrics-exporter'

log "Checking update state removal with the package"
ssh_guest 'set -eu; test -s /var/lib/gpu-metrics-exporter/update-metrics.json; sudo dpkg -r gpu-metrics-exporter; test ! -e /var/lib/gpu-metrics-exporter/update-metrics.json'

log "E2E passed: metrics, update, rate limits, refill recovery and update state lifecycle"
