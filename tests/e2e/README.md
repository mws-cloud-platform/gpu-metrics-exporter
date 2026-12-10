# AF_VSOCK end-to-end test

This test exercises the packaged receiver and exporter on a real AF_VSOCK
connection. It uses an Ubuntu 22.04 amd64 guest running under QEMU/TCG, not a
vsock loopback or a mocked transport.

## What it checks

The script builds two package versions from the **current working tree**, then:

1. Starts an Ubuntu 22.04 amd64 receiver in Docker and an Ubuntu 22.04 x86_64
   guest in QEMU with `vhost-vsock-pci` (default CID 104).
2. Installs the old exporter package in the guest and the new receiver package
   on the host. The receiver serves the new exporter package on vsock port 9999.
3. Runs `update -check` and a real `gpu-metrics-exporter update`.
4. Verifies the installed and running versions, the binary SHA-256, the service
   state, the disabled timer state, and a second `already up to date` check.
5. Waits for receiver-side confirmation that metrics from the updated process
   were decoded and passed to the consumer, including persistent update
   counters, both update versions and non-zero exporter uptime.
6. Floods metrics and `GET_VERSION` requests from the guest, verifies both rate
   limits, and verifies that both paths recover after token refill.
7. Verifies that the installer creates an empty update-metrics file, the upgrade
   preserves its counters, and package removal deletes the file.

No NVIDIA GPU is required. NVML errors are expected in the VM and do not prevent
the transport or update checks. The packages are unsigned, so the pci-attest
channel is outside this test's scope.

## Requirements

- Docker with privileged containers enabled. Docker Desktop on Apple Silicon is
  the primary tested configuration.
- `bash`, `curl`, `ssh-keygen`, `make`, and `awk` on the host.
- Network access for Ubuntu cloud images, Docker images, and Go modules.
- About 5 GiB of free disk space. QEMU/TCG makes the test relatively slow.

The script installs amd64 emulation through `tonistiigi/binfmt` only if a probe
fails. Both the receiver host and the QEMU runner are privileged Docker
containers. The runner uses `linux/arm64` by default; on an amd64 host set
`RUNNER_PLATFORM=linux/amd64`.

## Run

From the repository root:

```bash
make e2e
# or
tests/e2e/run.sh
```

Only one run can use the default container names and CID at a time. A normal
run removes its containers, temporary VM and generated test packages, and
restores the original files in `bin/`. Docker images are retained for caching.

Useful overrides:

```bash
OLD_VERSION=2026.12.04-1 NEW_VERSION=2026.12.04-2 tests/e2e/run.sh
GUEST_CID=105 SSH_PORT=2224 tests/e2e/run.sh
RUNNER_PLATFORM=linux/amd64 tests/e2e/run.sh
```

By default versions are `<today>-101` and `<today>-102`; `VERSION_DATE` overrides
the date portion. The version strings must be valid, ordered release versions
(`YYYY.MM.DD-N`) and their output files must not already exist in `dist/`.

## GitHub Actions

The `e2e` job in `.github/workflows/build.yml` runs this test on every tag and
by manual workflow dispatch. It uses an `ubuntu-22.04` VM runner with
`RUNNER_PLATFORM=linux/amd64`, loads `vhost_vsock` before starting the
containers, and has no release environment or signing secrets.

To run it against a branch, open **Actions → build → Run workflow** and select
that branch, or run:

```bash
gh workflow run build.yml --ref <branch>
```

## Debugging

`KEEP_E2E=1 tests/e2e/run.sh` keeps the containers, VM work directory, built
packages, and binaries on both success and failure. The script prints the work
directory path. On failure it also prints recent receiver logs and the guest
console.

After a kept run, remove `gpu-metrics-e2e-runner` and `gpu-metrics-e2e-host`,
delete the printed work directory and generated packages, and restore the
original binaries from the work directory's `original-bin/` if needed.

## Files

- `run.sh` orchestrates the complete scenario and cleanup.
- `Dockerfile` defines the Ubuntu host and QEMU runner environments.
- `vsock_load.go` is a temporary load client copied into the guest; it is not
  part of either production binary.
