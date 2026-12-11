# GPU metrics exporter

[![build](https://github.com/mws-cloud-platform/gpu-metrics-exporter/actions/workflows/build.yml/badge.svg)](https://github.com/mws-cloud-platform/gpu-metrics-exporter/actions/workflows/build.yml)
[![Go Report Card](https://goreportcard.com/badge/go.mws.cloud/gpu-metrics-exporter)](https://goreportcard.com/report/go.mws.cloud/gpu-metrics-exporter)
![Last Commit](https://img.shields.io/github/last-commit/mws-cloud-platform/gpu-metrics-exporter)
![Go Version](https://img.shields.io/badge/Go-1.25%2B-blue)
![License](https://img.shields.io/badge/License-Apache%202.0-blue)

## Goal
Install a GPU metrics exporter in the guest VM
and pass various GPU device metrics from the
guest VM to the host for observability and monitoring.

## How it works

### Guest -> Host transport
For transport between guest and host, we use
VSOCK sockets (AF_VSOCK) [doc](https://github.com/rust-vmm/vhost-device/blob/main/vhost-device-vsock/README.md).

To configure the VM, add a vsock device in the qemu command line:
```
-device vhost-vsock-pci,disable-legacy=on,guest-cid=3
```
where 3 (or another number >2) should be a unique guest VM ID (CID) on the host.

The host vsock socket always has `cid = 2`.

The host vsock specifies the port number on which it accepts incoming connections;
the guest side uses this port to connect to the host. The exporter CLI default is
port 9999; the deployed systemd units (see `systemd/`) use the same port.

So VSOCK provides socket-based client and server libraries;
see `pkg/vsock` code.

### GPU metrics exporter
The GPU metrics exporter is a guest binary that is a vsock client.
It knows the peer (some fixed port and host CID = 2).

The GPU metrics exporter periodically queries GPU metrics using [go-nvml](https://github.com/NVIDIA/go-nvml)
(plus the kernel log for XID/SXID errors and `systemctl` for fabric manager health) and sends them to the host.

Source code location: `cmd/gpu-metrics-exporter` and `pkg/gpumetricsexporter`.

### GPU metrics receiver
The GPU metrics receiver is a host-side component that accepts
connections from VMs, reads GPU metrics, and passes them to a specified
GPU metrics collector (another component) for further processing.

Source code location: `cmd/gpu-metrics-receiver` and `pkg/gpumetricsreceiver`.

The GPU metrics collector should convert CID into VMID, for example by parsing
and searching in running qemu command lines.

`GpuMetricsReceiverConfig` also accepts optional `OnConnectionOpen`,
`OnConnectionData` and `OnConnectionClose` callbacks for external logging or
connection accounting. Each has the signature `func(*GpuMetricsReceiver,
ConnectionEvent)`, so the external component also gets the serving receiver.
The event contains:

| Field | Description |
| --- | --- |
| `CID` | Peer VM CID |
| `Channel` | `unknown` before the first frame, then `metrics` or `update` |
| `DataSize` | Current inbound payload size in bytes, excluding frame headers; zero for open/close |
| `TotalBytes` | Total inbound payload bytes on the connection, including the current data event |

Open has the `unknown` channel and zero sizes. Close carries the final channel
and total. Callbacks run synchronously on each connection's goroutine, so they
must not block indefinitely and must be safe for concurrent use by different
connections. Any callback may be left nil.

Guests are less trusted than the host, so the receiver bounds what one can
consume. `GpuMetricsReceiverConfig` exposes these limits, each defaulted when
left at zero:

| Field | Default | Purpose |
| --- | --- | --- |
| `MaxConnections` | 64 | Total simultaneous guest connections, metrics and updates combined |
| `MaxConnectionsPerCID` | 4 | Simultaneous connections from one VM |
| `ReadTimeout` | 60 s | Per-frame read deadline |
| `WriteTimeout` | 60 s | Per-response write deadline for package downloads |
| `MetricsPerSecond` | 4 | Accepted metrics frames per second per CID, across reconnects |
| `UpdateRequestsPerSecond` | 64 | Metadata and package-range requests per second per CID, across reconnects |

Connections over a limit are closed immediately. The read deadline stops a guest
from sending a partial frame and going silent; the write deadline does the same
when a guest stops reading an update response. Neither can pin a goroutine and
an fd until the process exits.

The two rate limits use separate token buckets per CID, each with a one-second
burst. Reconnecting does not reset them. Metrics over the limit close the
connection before gzip/JSON decoding. An update request over the limit receives
`StatusUnavailable` with "retry later", which existing guests treat as a
temporary failure, and the update session ends. A negative config value disables
the corresponding limit explicitly.

Each update connection is additionally limited to 2048 requests and 64 MiB of
range data, enough for a maximum-size package using normal 60-KiB chunks.
Repeated ranges consume the same budget. Terminal errors are written before the
server waits, with a bounded read deadline, for the client to close. The per-CID
rate limits bound this work across reconnects as well.

The same listener also serves exporter updates. To enable that path, set the
package path on the receiver:

```text
GPU_METRICS_RECEIVER_EXPORTER_DEB=/packages/gpu-metrics-exporter_2026.11.24-1_amd64.deb
```

The receiver reads the version directly from the package's control file with
`pault.ag/go/debian/deb`. It runs no external commands and never invokes
`dpkg-deb`, so this also works in a minimal pod with the package mounted
read-only. At startup the receiver opens the regular file, checks that it is no
larger than 64 MiB, and calculates its SHA-256. Guests get that version, size
and digest, then verify the downloaded package's control file themselves. The
updater recomputes size and SHA-256 at the install boundary independently of
the transport client, so every package source is held to the same integrity
contract.

The open file, metadata and digest form one snapshot. Replace the package path
atomically and restart the receiver to publish another version; in-place edits
or an environment change do not reload it. If the variable is empty, metrics
work normally and update requests receive an explicit "unavailable" error.

`SetUpdatePackage(debPath)` swaps the served package at runtime
without restarting the receiver or closing the listener — the host agent wires
it to its update-enable flag, so toggling the flag needs no pod restart. An
empty path disables updates again; a package that cannot be opened is an error
and leaves the previous package serving. The
swap reaches update connections that classify their first frame after it: a
download already in flight finishes on the package it started with, and the
replaced package is closed once its last in-flight connection ends, so
toggling the flag back and forth cannot pile up open packages. Once the
receiver has served and stopped, `SetUpdatePackage` refuses until the next
`Run`: the swap could not take effect (every `Run` resets the served package
to the config baseline) and its package would stay open with nothing to close
it.

### Attested channel (pci-attest)
The exporter also hands every payload to the QEMU `pci-attest` device (PCI id
`1234:11e9`), when the guest has one. The device measures the calling process
against a manifest of its code pages that is signed with the operator key and
embedded in the binary itself (`.note.attest`), and keeps the payload only if
they match. The host reads the last accepted payload over QMP (`qom-get
last-payload` / `last-seq`) and can compare it with what arrived over vsock.
The guest is never told whether a payload was kept.

The exporter opens the device once at startup; a guest without it runs without
the channel. The device reports its protocol version in `STATUS[31:16]`; the
exporter speaks v1 and refuses any other (including a QEMU too old to report
one), logging one error at startup and running without the channel. Each send
waits at most 3 s for the device, and it never holds up the vsock send. Source
code location: `pkg/attest`.

The device vouches that the signed binary produced the bytes, not that they are
true: `libnvidia-ml`, the `systemctl` the exporter shells out to and the guest
kernel whose log it reads are not measured, and a guest with root can feed it
false inputs.

## Exported metrics

On every tick (default 10 s; the deployed systemd unit uses 60 s) the exporter
collects one `GpuMetrics` payload and ships it to the host. The wire format is
JSON → gzip, framed over vsock (see `pkg/gpumetrics`). Field names below are the
JSON keys as they appear on the wire. Every per-GPU field is collected on a
best-effort basis: unsupported features silently no-op and are left zero-valued
rather than failing the tick.

The facets NVML can decline to report — `ecc_info` and its counters,
`retired_pages`, `row_remapping_info`, `nvlink_info` — carry a `supported` flag
next to their `error`, and the two mean different things. `supported: false`
with an empty `error` is hardware: an Ampere card has no retired pages, a
pre-Ampere one no row remapping, a MIG-enabled one no volatile ECC counters.
A non-empty `error` is a query that broke, and that is the one worth alerting
on. Zero values only mean "zero" while `supported` is true.

Cumulative counters carry a `*_delta` field giving the change since the previous
tick (a counter reset/reboot yields 0). The baseline is the previous *collected*
snapshot, not the previous delivered one, which makes deltas additive: summing
`*_delta` across a run of payloads reconstructs the true increase even when
several backlog behind a slow send. The trade-off is that a payload which fails
to send takes its delta with it — that increase is not folded into the next
payload. Consumers that must not miss an increase should track the absolute
counter (`sbe_pages`, `correctable`, …), which every payload carries in full;
`*_delta` is a convenience for the common case.

### Payload envelope

| Field | Description |
| --- | --- |
| `wire_version` | Format version the exporter speaks (see [Wire format versioning](#wire-format-versioning)) |
| `source.vsock_client_id` | Guest VM vsock CID, filled in by the receiver from the peer address |
| `source.instance_id` | Cloud-init instance ID (read from `/var/lib/cloud/data/instance-id`) |
| `nvidia_driver_version` | Version of the loaded NVIDIA kernel module (e.g. `550.54.15`), read from `/proc/driver/nvidia/version`. It comes from the module rather than NVML, so it is there on a tick whose NVML init failed, and unlike `gpu_info[].driver_version` it is not something the library `nvml_library` measures reports about itself. Empty when it could not be read — `exporter_info.read_nvidia_driver_version_error` says why; empty with no error means an exporter that predates the field |
| `gpu_device_count` | Number of NVIDIA GPUs detected |
| `update_info` | Persistent self-update counters, versions and last error (see [Update telemetry](#update-telemetry-update_info)) |

### Wire format versioning

The exporter runs inside a guest VM. Exporter and receiver ship as independent
`.deb` packages, and an exporter can stay deployed for a long time, so the
receiver must decode every format version it has ever shipped. The metrics
protocol is one-way — the exporter never reads a metrics response — so all
metrics compatibility work lives on the receiver. The separate update protocol
on the same port is request/response and has its own version; it does not alter
`wire_version`.

`NewGpuMetricsFromBytes` reads `wire_version` first, decodes the payload with
the matching struct, and upconverts it to the current shape. **Consumers always
receive the current shape**; they never branch on version to read a field.

| Version | Shipped in | Changes |
| --- | --- | --- |
| 1 | `2026.07.29-1` | Original format. Carries no `wire_version` field, so an absent value is read as v1. Spells the PCIe throughput keys `tx_throughtput` / `rx_throughtput` |
| 2 | current | Renames those to `tx_throughput` / `rx_throughput`; adds `gpu_info[].mig_info` and `xid_errors.dropped_count`; splits "NVML does not report this" out of the error strings into a `supported` flag on `ecc_info`, its counters, `retired_pages`, `row_remapping_info` and `nvlink_info`, adds `ecc_info.error`, and stops emitting `nvlink_info.links[]` entries for link indices the GPU does not have |

`wire_version` on a decoded payload reports what the **exporter** spoke, not the
shape you are holding. It is the only way to tell "the exporter reported zero"
from "the exporter was too old to report at all" — a v1 payload has
`mig_info.supported = false` because v1 never queried MIG, not because the GPU
lacks it. The same holds for `retired_pages.supported`: v1's collector read the
field batch without checking each field's own status, so its counts are
uninitialised bytes exactly where support was missing, and the receiver carries
them through without claiming they were read. Aggregate `wire_version` across
the fleet to know when it is safe to drop support for a version.

When changing the format:

- **Additive changes need no bump.** An old receiver ignores unknown fields; a
  new receiver reads an absent field as zero.
- **Bump for anything else** — a renamed or retyped key, changed units, or
  restructured nesting. Then freeze the previous structs in
  `pkg/gpumetrics/vN/` and add an upconverter. Frozen packages are never edited:
  they describe bytes already in the field.
- **A changed encoding** (gzip+JSON → something else) is the one case a payload
  field cannot announce, since you must parse the payload to read it. Bump the
  frame `Magic` in `pkg/vsock/common` instead, so old receivers fail loudly
  rather than misparsing.
- `exporter_info.version` is a build ID, not a schema version. Never dispatch
  on it.

### Exporter health (`exporter_info`)

| Field | Description |
| --- | --- |
| `seqno` | Monotonically increasing tick sequence number |
| `timestamp` | Collection time, Unix UTC seconds |
| `version` | Exporter build version |
| `start_time` | Exporter process start time, Unix UTC seconds |
| `uptime_seconds` | Seconds since `start_time`; zero before the process run starts or if the clock is behind it |
| `init_nvml_error` | Error from NVML initialization, empty on success. A driver/library version mismatch — driver packages upgraded with the reboot still pending, say — is reported here while everything else keeps shipping, and `nvidia_driver_version` and `nvml_library.path` carry the module's and the library's versions. The exporter restarts itself on one only when that would load another library: the module was reloaded under it after an upgrade |
| `get_device_count_error` | Error from `DeviceGetCount`, empty on success |
| `read_instance_id_error` | Error reading the instance ID, empty on success |
| `read_nvidia_driver_version_error` | Error reading `/proc/driver/nvidia/version`, empty on success. The file exists only while the NVIDIA kernel module is loaded |
| `send_metrics_error_count` | Running total of send failures since start |
| `send_metrics_last_error` | Last send failure message; cleared on the next successful send, so non-empty means the channel is broken *now* |

### Update telemetry (`update_info`)

The updater runs as a separate process, so it accumulates one command's telemetry
and atomically merges it into `/var/lib/gpu-metrics-exporter/update-metrics.json`
under a lock. The exporter reads that snapshot on every tick. Counters survive
exporter restarts, reboots and package upgrades. The package installer creates an
empty file if none exists; removing or purging the package deletes it, while an
upgrade preserves it. A telemetry write failure is printed by the updater but
never fails the update itself.

| Field | Description |
| --- | --- |
| `version_check_attempts_total` | Host metadata requests, including `update -check` |
| `version_check_errors_total` | Failed host metadata requests or invalid returned version/size |
| `update_attempts_total` | Non-check update command attempts, including runs that find nothing to install |
| `update_errors_total` | Failed non-check update commands |
| `download_attempts_total` | Package downloads started |
| `download_errors_total` | Download, size, digest or downloaded-control-file failures |
| `install_attempts_total` | `dpkg -i` attempts |
| `install_errors_total` | Install or post-install service/version restoration failures |
| `last_attempt_time` | Last update or version-check attempt, Unix UTC seconds |
| `last_update_time` | Last successful package installation, Unix UTC seconds |
| `last_host_version` | Last valid package version returned by the host |
| `last_update_version` | Last successfully installed package version |
| `last_error` | Last update/version-check error; cleared after a successful command |
| `read_error` | Error reading the persistent snapshot in the exporter; empty on success |

### Fabric manager (`nv_fabric_manager_status`)

Health of the `nvidia-fabricmanager` service (relevant for multi-GPU NVLink
fabrics such as H100), queried via `systemctl`.

| Field | Description |
| --- | --- |
| `active` | `systemctl is-active` reports `active` |
| `enabled` | `systemctl is-enabled` reports `enabled` |
| `not_degraded` | `systemctl is-failed` reports `active` (i.e. not failed) |
| `error` | Error message if the check itself failed |

### XID / SXid errors (`xid_errors`)

GPU (Xid) and NVSwitch (SXid) error lines from the kernel log, read from
`/dev/kmsg`. A record counts only if the kernel logged it (facility `kern`;
whatever userspace writes into `/dev/kmsg` is filed as `user`), at `err` level
or worse, and its message starts with `NVRM: Xid (` or `nvidia-nvswitchN: SXid (`.
Lines are formatted as `dmesg` prints them: `[seconds.micros] message`.

The exporter keeps `/dev/kmsg` open and reads each record once, by sequence
number; on start it looks back `tickPeriod + 10 s`. A line is buffered as soon
as it is read and re-shipped on every payload until a payload carrying it is
confirmed delivered, so a transient send failure cannot lose an error, and the
pending lines ship even on a tick where reading the kernel log failed. The
pending buffer is capped; if it overflows (only reachable when the host has been
unreachable for a long time) the oldest lines are discarded and counted in
`dropped_count`, because an unbounded buffer would eventually push the frame
past the 64 KiB vsock limit and stop delivery altogether.

| Field | Description |
| --- | --- |
| `xid_errors` | XID/SXID lines read from the kernel log and not yet confirmed delivered |
| `dropped_count` | Cumulative lines discarded on buffer overflow; non-zero means XID errors were lost and only the guest's kernel log still has them |
| `kernel_log_lost_count` | Cumulative kernel log records, of any kind, overwritten in the ring buffer before the exporter read them; non-zero means any XID errors among them are lost, from the guest as well |
| `error` | Error reading the kernel log on this tick: no `/dev/kmsg`, no `CAP_SYSLOG`, or something other than the kernel log device at that path |

### NVML library (`nvml_library`)

pci-attest vouches for the exporter's own code, not for `libnvidia-ml`, which
every GPU number is read through: a guest with root can replace that library, or
preload another that overrides its functions, and have the attested exporter
report invented numbers. No check inside the guest can rule that out, so the
exporter judges nothing; each tick it measures what is actually mapped into its
process and reports it, and the host decides what to trust:

- compare `sha256` with the known builds of the driver version that
  `nvidia_driver_version` names (NVIDIA's packages, or the fleet majority:
  a thousand VMs on one driver version reporting one digest, and one reporting
  another, is the anomaly). That is the kernel module's version, not one the
  library reports about itself; exporters that predate the field leave only
  `gpu_info[].driver_version`. A payload whose `init_nvml_error` reports a
  version mismatch is the exception: its library is another version than the
  module by definition, and it carries no GPU numbers to vouch for;
- treat a non-empty `problems`, or a `traced_count` higher than the last
  payload's, as a reason to distrust the payload's GPU numbers.

| Field | Description |
| --- | --- |
| `path` | The mapped `libnvidia-ml` as the kernel names it (symlinks resolved; ` (deleted)` appended when the file was replaced on disk after loading, as a driver upgrade does). Empty when NVML did not load — `exporter_info.init_nvml_error` says why |
| `sha256`, `size` | Digest and length of the mapped file |
| `hashed_from` | `mapping`: read through `/proc/self/map_files`, the very inode in use. `path`: the exporter lacked `CAP_SYS_ADMIN` for that and read the file at `path` |
| `problems` | What a healthy exporter process does not have: `LD_PRELOAD`, `LD_AUDIT` or `LD_LIBRARY_PATH` set; a non-empty `/etc/ld.so.preload`; a tracer attached; an executable mapping that is neither the exporter, the C runtime nor `libnvidia-ml` and the driver libraries beside it (`libnvidia-*`, `libcuda`); a `libnvidia-ml` outside the system library directories, or with a file or parent directory not owned by root or writable by group or others. Empty when none was seen |
| `traced_count` | Cumulative count of debugger (ptrace) attachments to the exporter, sampled several times a second — so one that attaches and detaches between ticks is counted, unlike the point-in-time `traced by pid N` in `problems`. Watch the delta between payloads. It catches ordinary tools (`gdb`, `strace`), not a privileged guest user's other routes into process memory, which leave no tracer; a steady value proves nothing |
| `last_tracer_pid` | Guest pid of the most recent attachment counted in `traced_count` |
| `error` | Set when the measurement itself failed; the other fields are then partial |

What it cannot see: a modified NVIDIA kernel module (the open GPU kernel modules
make that easy for root on a guest without Secure Boot and lockdown), or code
injected into the exporter after a tick's check. Numbers that anything important
depends on are better taken on the host.

### Per-GPU metrics (`gpu_info[]`)

One entry per detected GPU. `error` is set and the remaining fields are left
zero when the device handle cannot be opened.

**Identity & driver**

| Field | Description |
| --- | --- |
| `index` | GPU index in the system |
| `uuid` | GPU UUID |
| `name` | GPU product name |
| `serial` | GPU serial number |
| `architecture` | Architecture name (Kepler, Maxwell, … Hopper, Blackwell) |
| `driver_version` | NVIDIA driver version |
| `vbios_version` | VBIOS version |
| `driver_model` | Driver model (e.g. `WDDM`) |
| `error` | Per-GPU collection error, empty on success |

**Thermal & power**

| Field | Description |
| --- | --- |
| `temperature_celsius` | GPU temperature |
| `memory_temperature_celsius` | Memory temperature |
| `power_usage_watts` | Current power draw |
| `power_limit_watts` | Configured power limit |
| `fan_speed_percent` | Fan speed (0 for data-center GPUs without a fan) |

**Memory**

| Field | Description |
| --- | --- |
| `memory_total_bytes` | Total VRAM |
| `memory_used_bytes` | Used VRAM |
| `memory_free_bytes` | Free VRAM |
| `bar1_memory_total_bytes` | Total BAR1 memory |
| `bar1_memory_used_bytes` | Used BAR1 memory |
| `bar1_memory_free_bytes` | Free BAR1 memory |

**Utilization & clocks**

| Field | Description |
| --- | --- |
| `utilization.gpu_percent` | GPU utilization |
| `utilization.memory_percent` | Memory controller utilization |
| `decoder_utilization_percent` | Decoder utilization |
| `encoder_utilization_percent` | Encoder utilization |
| `clocks.graphics_mhz` | Graphics clock |
| `clocks.memory_mhz` | Memory clock |
| `clocks.sm_mhz` | SM clock |
| `fan_speed_percent` | Fan speed percentage |

**PCIe**

| Field | Description |
| --- | --- |
| `pci_info.bus_id` | Guest PCI bus ID, formatted `domain:bus:device.function` |
| `pci_info.domain`, `bus`, `device`, `function` | Guest PCI location components; `function` is read from NVML's full bus ID |
| `pci_info.pci_generation` | Current PCIe link generation |
| `pci_info.link_width_current` | Current PCIe link width |
| `pci_info.max_pci_generation` | Maximum supported PCIe generation |
| `pci_info.max_link_width` | Maximum supported link width |
| `pci_info.tx_throughput` | PCIe TX throughput (kB/s; can be 0 when idle) |
| `pci_info.rx_throughput` | PCIe RX throughput (kB/s; can be 0 when idle) |

**Compute mode & performance state**

| Field | Description |
| --- | --- |
| `compute_mode` | Compute mode label (`Default`, `Exclusive Process`, …) |
| `compute_mode_value` | Numeric compute mode |
| `performance_state` | Performance state label (`P0`…`P15`) |
| `performance_state_value` | Numeric performance state |
| `persistence_mode` | Persistence mode (0/1) |

**MIG (Multi-Instance GPU)**

| Field | Description |
| --- | --- |
| `mig_info.supported` | NVML reports MIG as available on this GPU (false on pre-Ampere cards) |
| `mig_info.enabled` | MIG mode currently in force |
| `mig_info.pending_enabled` | MIG mode NVML will apply after the next GPU reset |
| `mig_info.pending_change` | `enabled` and `pending_enabled` disagree — the configured partitioning is not the running one, and a GPU reset is required |
| `mig_info.instance_count` | Number of instantiated MIG devices |
| `mig_info.instances[]` | One entry per MIG device (see below) |
| `mig_info.error` | Error message if the MIG query itself failed |

Each `mig_info.instances[]` entry:

| Field | Description |
| --- | --- |
| `index` | NVML MIG device index on the parent GPU. Sparse: a partitioning leaves gaps, so indices are not consecutive |
| `uuid` | MIG device UUID (`MIG-…`) |
| `name` | Instance product name, e.g. `NVIDIA A100-SXM4-40GB MIG 3g.20gb` |
| `gpu_instance_id` / `compute_instance_id` | Identifiers NVML and `nvidia-smi` use to name the partition |
| `memory_total_bytes` / `memory_used_bytes` / `memory_free_bytes` | Memory scoped to this instance |
| `multiprocessor_count` | SMs assigned to the instance |
| `gpu_instance_slice_count` / `compute_instance_slice_count` | Partition size in the card's slice units (e.g. 3 of 7) |
| `error` | Error message if this specific instance could not be read |

> Note: when MIG is enabled, NVML answers many whole-device queries with
> `NOT_SUPPORTED` — utilization, per-device volatile ECC counters, clocks. Those
> fields are then reported as `0`, following the same best-effort rule as any
> unsupported feature. Check `mig_info.enabled` before reading a zero as a
> genuinely idle GPU.
| `cuda_compute_capability.major` / `.minor` | CUDA compute capability |

**ECC (`ecc_info`)** — counters are populated when ECC is enabled.

| Field | Description |
| --- | --- |
| `supported` | NVML answered the ECC-mode query. False with an empty `error` is a part without ECC; false with an `error` is a query that broke — both otherwise look like ECC switched off |
| `enabled` | ECC currently enabled |
| `pending` | ECC enable pending a reboot |
| `mode` | `Enabled` / `Disabled` |
| `error` | Error message if the ECC-mode query failed |
| `dram_errors`, `sram_errors` | Counters per memory location, each split into `volatile` (since reset) and `aggregate` (lifetime) |
| `*.volatile.supported` | NVML served this counter scope. A MIG-enabled GPU declines the whole volatile scope while still serving the aggregate one |
| `*.volatile.correctable` / `uncorrectable` | Cumulative ECC error counts |
| `*.volatile.correctable_delta` / `uncorrectable_delta` | Per-tick change |
| `*.aggregate.*` | Same fields for the lifetime scope |
| `*.error` | Error message if a counter read failed |
| `retired_pages.supported` | False on every Ampere-and-later GPU: page retirement was replaced by row remapping, so read `row_remapping_info` there |
| `retired_pages.sbe_pages` / `dbe_pages` | Retired pages (single-bit / double-bit errors) |
| `retired_pages.pending_pages` | Pages pending retirement |
| `retired_pages.*_delta` | Per-tick change for each retired-page counter |
| `retired_pages.error` | Error message |

**Row remapping (`row_remapping_info`)**

| Field | Description |
| --- | --- |
| `supported` | False on pre-Ampere GPUs, which retire pages instead — the mirror of `retired_pages` |
| `pending` | Remapping pending |
| `failed` | Remapping failed |
| `correctable` / `uncorrectable` | Cumulative remapped rows |
| `correctable_delta` / `uncorrectable_delta` | Per-tick change |
| `error` | Error message |

**Clocks throttling (`clocks_throttle_info`)**

| Field | Description |
| --- | --- |
| `throttle_reasons` | Bitmask of active throttle reasons |
| `throttle_reasons_string` | Human-readable throttle reasons (`None` if idle) |
| `event_reasons` | Bitmask of clock event reasons |
| `event_reasons_string` | Human-readable event reasons |

**NVLink (`nvlink_info`)** — one `links[]` entry per link the GPU actually has,
not one per possible link index: NVML's ceiling is 18 while an A100 has 12.
Match on `index` rather than on position in the array.

| Field | Description |
| --- | --- |
| `supported` | NVML reported at least one link. False means the GPU has no NVLink — which is what tells that apart from links that could not be enumerated, since neither produces entries |
| `links[].index` | Link index as NVML numbers it |
| `links[].state` | Link state (`Active`, `Inactive`, `Sleep`, `Unknown`) |
| `links[].errors` | Map of NVML error-counter type → cumulative count. A missing key means NVML does not serve that counter, the normal answer for an inactive link |
| `links[].errors_delta` | Map of error-counter type → per-tick change |
| `links[].error` | Error message if a link query failed for some reason other than the counter being unavailable |

## Kubernetes DaemonSet & NVIDIA GPU Operator

`gpu-metrics-exporter` can run as a Kubernetes `DaemonSet` on GPU worker nodes (VMs with AF_VSOCK support).

### Features
- **NVIDIA GPU Operator compatibility**: automatically discovers `libnvidia-ml.so.1` across driver container paths (`/run/nvidia/driver/usr/lib/x86_64-linux-gnu`, `/run/nvidia/driver/usr/lib64`), container toolkit paths (`/usr/local/nvidia/lib64`), and host paths under `/host`. Can be overridden via `GPU_METRICS_EXPORTER_NVML_LIB_PATH`.
- **AF_VSOCK transport**: connects to `VMADDR_CID_HOST` (CID 2) via kernel `AF_VSOCK` sockets.
- **Node & hardware diagnostics**: reads `/dev/kmsg` (kernel ring buffer for XID/SXID errors) and inspects `nvidia-fabricmanager` via host `chroot`.
- **Host instance identification**: mounts `/var/lib/cloud/data/instance-id` directly from the host.

### Configuration

The exporter supports configuration via both environment variables (with optional `GPU_METRICS_EXPORTER_` prefix) and CLI flags:

| Environment Variable | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `GPU_METRICS_EXPORTER_SERVER_PORT` / `SERVER_PORT` | `-serverPort` | `9999` | Destination vsock port on host CID 2 |
| `GPU_METRICS_EXPORTER_TICK_PERIOD` / `TICK_PERIOD` | `-tickPeriod` | `10` (systemd / k8s: `60`) | Collection interval in seconds |
| `GPU_METRICS_EXPORTER_LOG_LEVEL` / `LOG_LEVEL` | `-logLevel` | `info` | Logging level (`debug`, `info`, `warn`, `error`) |
| `GPU_METRICS_EXPORTER_NVML_LIB_PATH` / `NVML_LIB_PATH` | `-nvmlLibPath` | `""` (auto) | Explicit path to `libnvidia-ml.so.1` |
| `GPU_METRICS_EXPORTER_INSTANCE_ID_PATH` / `INSTANCE_ID_PATH` | `-instanceIdPath` | `/var/lib/cloud/data/instance-id` | Path to cloud-init instance ID |
| `GPU_METRICS_EXPORTER_HOST_ROOT` / `HOST_ROOT` | `-hostRoot` | `/` (k8s: `/host`) | Host root filesystem mount point for chroot |

### Mutual exclusion with systemd (.deb) package

> [!WARNING]
> **Do not run both the systemd `.deb` service and the Kubernetes DaemonSet on the same node / VM.**
> All processes and containers running inside a single VM share the same guest vsock CID. If both the host systemd service (`gpu-metrics-exporter.service`) and the DaemonSet pod run concurrently, two independent metric streams will connect from the same CID to the host receiver. This causes interleaved sequence numbers (`seqno`), duplicated XID error reporting, and corrupted counter deltas (`*_delta`).
>
> If your GPU worker node image already includes the `.deb` package, disable the host service before deploying the DaemonSet:
> ```bash
> sudo systemctl disable --now gpu-metrics-exporter
> ```

### Deployment

1. Build the container image:
```bash
make docker-image DOCKER_IMAGE_NAME=<registry>/gpu-metrics-exporter:<tag>
docker push <registry>/gpu-metrics-exporter:<tag>
```

2. Deploy using Helm (recommended):
```bash
helm upgrade --install gpu-metrics-exporter ./charts/gpu-metrics-exporter \
  --namespace kube-system \
  --create-namespace
```

Or apply raw Kubernetes manifests:
```bash
kubectl apply -f k8s/daemonset.yaml
```

## Updating

On a VM where the exporter was installed from the `.deb`, one command upgrades
it to the package served by its host and restarts the service:

```bash
sudo gpu-metrics-exporter update
gpu-metrics-exporter update -check  # needs no root
```

The updater connects to host CID 2 on the **same vsock port used for metrics**.
The receiver distinguishes the versioned update protocol by the first frame's
magic, so no second listener is needed. `GET_VERSION`
returns the host's version, package size and SHA-256. The guest then sends
`READ(offset, length)` requests and receives up to 60 KiB per response, truncated
at EOF, until the announced size has been downloaded. There is no HTTP client,
GitHub API request or network fallback.

Configure the package and its externally supplied version on the receiver as
described [above](#gpu-metrics-receiver). After download, the guest verifies the
whole file's size and SHA-256 and uses `dpkg-deb --field` locally to check that
its control file names `gpu-metrics-exporter`, `amd64` and exactly the announced
version. Only then does it run `dpkg -i`. Thus a receiver environment version
that does not match the mounted `.deb` cannot cause an installation.

The service is left as it was, enabled or disabled, running or stopped. If it
was running, it now runs the new binary. Every release's maintainer scripts
disable and stop the service, then enable and start it again, whatever state it
was in, so `update` restores that state itself. A stopped service is a special
case: installing the package would start it, and on a Kubernetes node, where
the DaemonSet runs the exporter, two exporters on one VM corrupt each other's
stream (see [above](#mutual-exclusion-with-systemd-deb-package)). So `update`
refuses while the service is stopped, unless given `-force`, which updates
anyway and stops the service again right after.

| Flag | Effect |
| --- | --- |
| `-check` | Report whether the host has a newer package; change nothing |
| `-force` | Install the host package even when it is not newer than the installed one, when the installed version cannot be compared (a development build), or while the service is stopped |
| `-serverPort` | Host vsock port; overrides `GPU_METRICS_EXPORTER_SERVER_PORT` / `SERVER_PORT` |

`update` refuses to run:

- **in a Kubernetes pod.** There the exporter comes from the DaemonSet's image,
  which the cluster admin rolls out (`helm upgrade`, or a new image tag);
- without root, or on a system not running systemd;
- **where the package is not installed.** `update` upgrades; it does not
  install. Install the first `.deb` by hand.

Releases up to and including `2026.10.06-1` do not know the command: they
ignore the argument and start a second exporter in the foreground, next to the
service. Upgrade those once by hand
(`sudo dpkg -i gpu-metrics-exporter_<tag>_amd64.deb`). From then on, `update`
works, and [auto-update](#auto-update) is on.

Both the running exporter and `update` accept `-serverPort` and read
`GPU_METRICS_EXPORTER_SERVER_PORT`, then `SERVER_PORT`, with CLI default 9999;
an explicit flag overrides the environment. The packaged exporter and update
units both pass `-serverPort 9999`, matching the receiver unit. A custom
exporter installation must configure the same port for `update`, using either
its flag or the shared environment value. No TCP connectivity, DNS, HTTPS proxy
or GitHub access is needed by the new updater.

The frame hashes protect individual responses and SHA-256 checks the complete
transfer; the control-file checks bind those bytes to the announced version.
The trust decision is the host operator's choice of `.deb`, not independent
package provenance. This is not a package signature. The pci-attest signature
still covers only the exporter's code pages, not the package or its maintainer
scripts, which run as root.

Exporter versions predating vsock update still use their old GitHub updater.
If such a guest cannot reach GitHub, install a vsock-capable package once by
hand. New exporters can update only after the host receiver supports the update
protocol; until then their automatic checks fail temporarily without changing
the installation.

### Auto-update

The package also installs a systemd timer that runs the same update every
8 hours. Each check is delayed by up to another hour at random, so a fleet does
not check, or roll out a release, all at once.

```bash
gpu-metrics-exporter auto-update status          # on or off, next and last check (needs no root)
sudo gpu-metrics-exporter auto-update disable    # turn it off
sudo gpu-metrics-exporter auto-update enable     # turn it back on
```

Auto-update is on by default. The package turns it on whenever it installs the
timer for the first time: on a fresh install, on the upgrade from a release
without it, and on a reinstall after removal. After that, the setting is the
admin's and upgrades keep it. The setting is the timer's own: `auto-update
disable` is `systemctl disable --now gpu-metrics-exporter-update.timer`, and
either one lasts.

An automatic update (`gpu-metrics-exporter-update.service`, which runs
`update -auto`) does what `update` does, with two differences:

- **It leaves a stopped service alone** instead of refusing. On a Kubernetes
  node whose DaemonSet runs the exporter, the timer therefore does nothing.
- **A failure before anything was installed exits with status 75**, which the
  unit counts as success. That covers an unavailable host update service, a
  protocol/timeout failure, or a download whose size, digest or control file
  does not check out. The next check tries again, and a VM without a working
  host update path does not show a failed unit three times a day. A failed
  install does fail the unit.

Each run's output is in `journalctl -u gpu-metrics-exporter-update`.

Auto-update follows the package configured on each host, not GitHub's *latest*
release. Publishing a GitHub Release still produces the signed artifacts but
does not itself roll them out. To roll out a version, atomically place its
`.deb` at the configured host path and restart the receiver. The receiver reads
the release version from the package itself. Each VM with auto-update on
then picks it up within about 9 hours. The announced version must be a release
version (`YYYY.MM.DD-N`), not a prerelease or development build.

## How to build
```bash
make docker-build
```
This produces two Linux amd64 binaries: `bin/gpu-metrics-exporter` and `bin/gpu-metrics-receiver`.

To build `.deb` packages (including on macOS, without installing `dpkg-deb`):
```bash
make deb VERSION=2026.06.08-2
```
Both the binaries and the packages are built in Docker. This writes `dist/gpu-metrics-exporter_<version>_amd64.deb` and `dist/gpu-metrics-receiver_<version>_amd64.deb`. If `VERSION` is omitted, it falls back to `git describe --tags --always`.

After `make docker-build`, `make docker-package` packages the existing binaries in Docker without rebuilding them. `make package` is the host-side equivalent used by CI and requires local `dpkg-deb`.

The pci-attest device accepts payloads only from a signed exporter (an unsigned
one runs normally, but the device ignores it). Signing patches the manifest into
the binary in place, after the build:
```bash
make docker-build && make sign SIGN_KEY=operator.pem
make deb VERSION=2026.06.08-2 SIGN_KEY=operator.pem   # signs, then packages
```
The manifest also carries a monotonic version, taken from the `ATTEST_VERSION`
file at the repository root (currently `1`). The device refuses any build whose
version is below its `min-version`, so this is how old builds are retired:

1. Raise `ATTEST_VERSION` in the same commit as the fix that old builds lack,
   and tag a release from it. Never lower it.
2. Once the new release is deployed, raise the hosts' `min-version` to the same
   number (`-device pci-attest,min-version=N`, or live with `qom-set`).

The version lives in the repository rather than in CI settings so that a
release signs with the number from its own tagged commit: re-releasing old code
yields the old number, which the raised `min-version` still refuses. Each
GitHub Release's notes start with the version it was signed with.
`make sign ATTEST_VERSION=N` overrides it for local experiments only.

The host needs only the public key:
```bash
openssl rsa -in operator.pem -pubout -RSAPublicKey_out -outform DER -out operator-pub.der
```
To check a signed binary the way the device will (the note where the device
finds it, the signature against that public key, the manifest against the
binary's own code pages, the signed version), without running it:
```bash
make verify-signature VERIFY_KEY=operator-pub.der
```
Keep the exporter dynamically linked: go-nvml relies on `ld.so` to bind the NVML
symbols after `dlopen`, so a `-static` build crashes on its first NVML call.

Other targets: `make docker-test` (test suite in the build container), `make lint`
(golangci-lint, pinned to the same image CI uses), and `make cover` (coverage
across all packages, including the Linux-only tests).

For a full package-level test over real AF_VSOCK, `make e2e` starts an Ubuntu
22.04 guest in QEMU, updates a running exporter, and exercises both receiver
rate limits. See [tests/e2e/README.md](tests/e2e/README.md) for requirements,
configuration, and debugging.

The build image installs packages from Ubuntu's own archives. Where those are
slow or blocked, substitute a mirror:

```bash
docker build --platform linux/amd64 -f docker/Dockerfile \
  --build-arg APT_MIRROR=http://mirror.yandex.ru/ubuntu .
```

The Go toolchain tarball is checksum-verified during the build; `GO_SHA256` in
`docker/Dockerfile` must be updated whenever `GO_VERSION` is.

CI (`.github/workflows/build.yml`) runs the test suite (`make docker-test`, in a linux/amd64 container), then builds the binaries on every commit / pull request (uploaded as a workflow artifact, not published), and runs the tests + builds + publishes the `.deb` packages to a GitHub Release on a tag push, using the tag name as the version. On tag pushes and manual workflow dispatch it also runs the full AF_VSOCK test (`make e2e`) in a separate job without release secrets.

Only a release signs the exporter: branch and pull-request builds stay
unsigned. The release job runs in the GitHub environment `release`, and the
keys are that environment's secrets — never repository secrets, which any
workflow pushed on any branch can read. The environment admits tag runs only
and holds each one for a reviewer's approval (Actions → the run → *Review
deployments*), so a writer who tags a commit with a doctored workflow cannot
reach the key unseen. In the release job, the private key exists for the one
step that signs; the job then packages the signed binary (`make package`) and
verifies the exporter inside the `.deb` against the public key before anything
is uploaded. Both secrets are required:

| `release` secret | Contents |
| --- | --- |
| `ATTEST_SIGNING_KEY` | the operator's RSA private key (PEM) |
| `ATTEST_PUBLIC_KEY` | the public key the hosts' QEMU is started with, as base64 of the DER (or PEM) |

Verifying against the hosts' public key, rather than one derived from the
signing key, is what makes a CI key that does not match the fleet's fail the
release. One script sets all of it up:
```bash
scripts/gen-attest-keys.sh        # -R OWNER/REPO, -o PATH; -f to rotate
```
It creates the `release` environment if it is missing (tags only, you as the
required reviewer) and refuses to upload into an existing one that lets runs
through unapproved, or while `ATTEST_SIGNING_KEY` is still a repository
secret. It generates the pair in a private directory in RAM (a RAM disk on
macOS, `/dev/shm` on Linux), checks it, sets both secrets with `gh`, saves
`operator-pub.der` for the hosts, and shreds and removes the directory on any
exit — so the private key ends up only in the secret, which cannot be read
back. It refuses to replace existing keys without `-f`: that rotates the key,
and every host's `pubkey` must follow.

## License
This project is licensed under the [Apache License 2.0](LICENSE).

Copyright 2026 MWS Cloud Platform. See [NOTICE](NOTICE) for details.

### Third-party dependencies
This project redistributes or depends on third-party software under their own licenses:

| Dependency | License |
| --- | --- |
| [github.com/NVIDIA/go-nvml](https://github.com/NVIDIA/go-nvml) | Apache License 2.0 |
| [go.uber.org/zap](https://github.com/uber-go/zap) | MIT |
| [go.uber.org/multierr](https://github.com/uber-go/multierr) | MIT |
| [github.com/cespare/xxhash/v2](https://github.com/cespare/xxhash) | MIT |
| [golang.org/x/sys](https://go.googlesource.com/sys) | BSD-3-Clause |
| [github.com/stretchr/testify](https://github.com/stretchr/testify) | MIT |
| [github.com/davecgh/go-spew](https://github.com/davecgh/go-spew) | ISC |
| [github.com/pmezard/go-difflib](https://github.com/pmezard/go-difflib) | BSD-3-Clause |
