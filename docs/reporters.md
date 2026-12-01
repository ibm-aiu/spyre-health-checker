# Reporters

The health checker supports a pluggable reporter framework. Each reporter is an
independent source of `[]DeviceState`; results from all active reporters are
combined by `Merge()` using priority-based, safety-first conflict resolution.

Reporters are enabled via the `--enabled-reporters` flag (comma-separated):

| Reporter | Flag value | Priority | Description |
|---|---|---|---|
| LSPCIReporter | `lspci` | 1 (lowest) | Reads card state from `lspci -vvvnn` output (default) |
| CardmgmtReporter | `cardmgmt` | 5 | Queries the `aiu-cardmgmt-health-api` sidecar over a UNIX socket |
| FailedPodLogReporter | `log` | 10 (highest) | Watches Kubernetes pods for RAS hardware errors in their logs; off by default, enabled only when listed in `--enabled-reporters` |

## Merge and priority rules

`Merge()` builds a single authoritative device state map across all active
reporters. For each PCI address, a new entry from a higher-priority reporter
replaces the existing entry **with one exception: an error state is sticky**.

| Existing state | Incoming state | Higher priority? | Result |
|---|---|---|---|
| `ONLINE` | `IN_ERROR` | Yes | `IN_ERROR` -- higher authority marks unhealthy |
| `ONLINE` | `ONLINE` | Yes | `ONLINE` -- source and priority updated |
| `IN_ERROR` | `IN_ERROR` | Yes | `IN_ERROR` -- higher authority updates attribution |
| `IN_ERROR` | `ONLINE` | Yes | **`IN_ERROR` kept** -- no reporter can silently clear an error |

The last rule means that once any reporter marks a device `IN_ERROR`, that state
persists until the health-checker process restarts -- no lower-priority reporter
reporting `ONLINE` can override it. This is intentional: a hardware error should
require explicit operator action to clear.

If a reporter's `Collect()` returns an error, it is skipped and the remaining
reporters still contribute their results, so a single unavailable source does
not blank out the device list. What the health checker publishes then depends on
whether it has had a complete result (one in which no reporter failed):

- **Before the first complete result** (at start-up, or while a reporter has never worked), it
  publishes what the working reporters found, and follows them at every check. This is the only
  way to publish anything while, for example, the card management sidecar is down.
- **After a complete result**, it keeps publishing the last complete result for as long as a reporter
  fails, and goes back to the merged result when the reporter returns. A partial result lacks what the
  failed reporter knew and could show a card as healthy that was reported faulty a moment ago.
- **With no result at all**, nothing new is published.

The driver check and the node health override are applied to whichever result is published, so an
override written while a reporter is down still takes effect. The error is logged at every check and
says which result was published.

See [`enhancements/reporter-framework.md`](../enhancements/reporter-framework.md)
for the full design specification.

The node health override is not a reporter. It is applied after `Merge()` and the driver check, because
`Merge()` never turns an `IN_ERROR` back into `ONLINE`. See
[Health indicators](health-indicators.md#stage-3----node-health-override-optional).

## lspci reporter

Runs `lspci -vvvnn`, filters for IBM Spyre PF (`1014:06a7`) and VF (`1014:06a8`)
devices, and classifies each:

| Condition | State |
|---|---|
| Revision == `ff` | `DEVICE_STATE_IN_ERROR` |
| All other revisions | `DEVICE_STATE_ONLINE` |

Only the standard output of `lspci` is parsed. Anything `lspci` writes on standard error (for example a
permission or database warning) is kept apart and logged once per process, so it cannot be mistaken for the start
of a device block. The device header of a block is the first line that starts in column 0 and has the form
`<address> <description> [vendor:device] (rev NN)`; text in front of it is ignored.

A block that concerns a Spyre device but is not turned into a device is counted in the log line of every run
(`lspci found 3 Spyre device(s), skipped 1 (no-header: 1)`), and the first example of each reason is logged once:

| Reason | Meaning |
|---|---|
| `no-header` | the block mentions Spyre or a Spyre PCI ID but has no parsable device header |
| `rev-01` | a Spyre device with revision `01`, which is ignored |

Blocks of other devices are ignored without a report.

After all reporters run, `healthcheck.go` additionally checks the kernel driver
symlink at `/sys/bus/pci/devices/<pciAddress>/driver` for each non-pseudo device.
If `os.Stat()` fails or times out (5 s), the device is forced to
`DEVICE_STATE_IN_ERROR` regardless of what any reporter returned. This check
runs outside the reporter pipeline and overrides all reporter results.

Priority: `PriorityLSPCI = 1`.

## cardmgmt reporter

The `cardmgmt` reporter calls `GetCardHealth` on the
`aiu-cardmgmt-health-api` sidecar (which runs
in the cardmgmt worker Pod on the same node) for each PCI slot discovered by
`lspci`, and maps the response to `DEVICE_STATE_ONLINE` / `DEVICE_STATE_IN_ERROR`.
Only the physical functions (PFs) are queried, because card management tracks PFs only;
each VF takes the state of the PF in the same PCI slot (function 0).

Priority: `PriorityCardmgmt = 5`.

**Sidecar responses.** The `health` field of `GetCardHealth` is mapped as follows. Both
generations of the sidecar are supported:

| `health` | Sidecar | Meaning | Device state |
|---|---|---|---|
| `healthy` | 0.0.4 and earlier | card online | `ONLINE` |
| `unhealthy` | 0.0.4 and earlier | any other status (no detail) | `IN_ERROR` |
| `online` | 0.0.5 and later | PF booted and privileged VF opened | `ONLINE` |
| `offline` | 0.0.5 and later | PF offline | `OFFLINE` |
| `starting` | 0.0.5 and later | boot in progress | `BOOTING` |
| `pfcheck` | 0.0.5 and later | boot step: PF being checked | `BOOTING` |
| `pfbooted` | 0.0.5 and later | boot step: PF booted, privileged VF not yet opened | `BOOTING` |
| `pf-quiescing` | 0.0.5 and later | PF being quiesced | `SHUTTING_DOWN` |
| `failed` | 0.0.5 and later | PF or privileged VF failed | `IN_ERROR` |
| `na` | 0.0.5 and later | card management has no entry for the slot | slot skipped; the other reporters decide (strict mode: `UNSPECIFIED`) |
| any other value | -- | not known to this version | `UNSPECIFIED` |

Only `healthy` and `online` are `ONLINE`: a card that is not fully up is never offered to a
workload, whichever of the other states it is in. `RUNNING_DIAGNOSTICS` is not produced by this
reporter because card management does not report a matching status. `REMOVED` is set by the health
checker itself when a device disappears. A slot whose call fails (RPC or sidecar error code), and a
slot with status `na`, is skipped: the other reporters decide for it, so a card is not withdrawn only
because card management does not cover it. `na` is the answer for a card that card management has not
discovered or excludes by its filter, and for every slot from a card management that predates DRA
(it finds cards through the node's allocatable resources, which stay empty in DRA mode). The first
such slot per process is logged.

**Strict mode.** The flag `--cardhealth-strict-na=true`, or the environment variable `CARDHEALTH_STRICT_NA=true`,
reports such a slot as `UNSPECIFIED` instead, so that it is not offered. Without the flag the variable decides, and
with neither the default is off. A flag that is given wins over the variable, so `--cardhealth-strict-na=false` turns
strict mode off whatever the variable says. A value that is not a boolean stops the health checker at start, whether
it comes from the flag or from the variable. `UNSPECIFIED` means "not known", not a fault: it is not `IN_ERROR` (see
[Health indicators](health-indicators.md#unspecified-is-not-in_error)).

- **Environment variable (recommended for the operator):** `spec.healthChecker.env` of the SpyreClusterPolicy merges by
  name, so the other arguments stay as they are.
- **Flag:** `spec.healthChecker.args` replaces the whole argument list of the DaemonSet, so the flag has to be added to
  the arguments that the operator would have set (`--timer`, `--socket`, `--enabled-reporters`). Write the flag as one
  argument, `--cardhealth-strict-na=true`. As two list items (`--cardhealth-strict-na` then `true`) Go reads the flag as
  true, takes `true` as the first argument that is not a flag, and ignores every flag after it (any other word there does the same); the health checker
  detects an argument left after the flag and stops at start; for a boolean the message shows the form that works.
- A health checker image that does not have the flag stops at start on an unknown flag, while it ignores an unknown
  environment variable. Use the variable when the image version is not known.

**Flags / environment variables:**

| Flag | Env var | Default | Description |
|---|---|---|---|
| `--cardhealth-socket` | `CARDHEALTH_GRPC_SOCKET` | `/var/run/cardmgmt-health-check-api/health-check-api.sock` | UNIX socket path of the sidecar |
| `--cardhealth-strict-na` | `CARDHEALTH_STRICT_NA` | `false` | `true`: a slot with status `na` is reported `UNSPECIFIED` (not offered). `false`: the other reporters decide for it. The flag wins over the variable |
| `--tls-cert` | `SPYRE_TLS_CERT` | `/etc/spyre-health-checker/certs/tls.crt` | Client certificate presented to the sidecar (same cert used for Channel A) |
| `--tls-key` | `SPYRE_TLS_KEY` | `/etc/spyre-health-checker/certs/tls.key` | Private key for the client certificate |
| `--tls-ca` | `SPYRE_TLS_CA` | `/etc/spyre-health-checker/certs/ca.crt` | CA used to verify the sidecar's server certificate |

The sidecar requires mutual TLS (`require_client_auth` set to `True`) and
additionally checks that the client certificate carries a non-empty Subject
Organization field (mirroring Channel A's `authorizeClientCert`). The same
certificate material used for the `spyre-health-checker` gRPC server (Channel A)
is reused here -- certificates generated by `hack/gen-local-certs.sh` satisfy both
requirements (`extendedKeyUsage = serverAuth,clientAuth`, `O = SpyreDev`).

See [TLS reference](tls.md) for the full certificate requirements and
troubleshooting guide, and [Kubernetes deployment](deployment.md) for how to wire
the socket across Pod boundaries.

## Failed pod log reporter

The failed pod log reporter is **off by default**. Enable it by adding `log` to
`--enabled-reporters` (for example `--enabled-reporters=lspci,cardmgmt,log`); it also
needs the RBAC described in [Kubernetes deployment](deployment.md#rbac). When it is not listed, the pod
watcher is not started and no Kubernetes API access is needed. It carries the
highest priority (`PriorityLog = 10`) so that a RAS-detected hardware error
always overrides any `ONLINE` assertion from `lspci` (1) or `cardmgmt` (5).

**How it works:**

The reporter runs a background goroutine (started by `FailedPodLogReporter.Start()` in
`main.go`) that watches the Kubernetes API for pods on the local node that:

1. Request at least one `ibm.com/spyre_*` resource, **and**
2. Are in `Failed` phase **or** have a container in `CrashLoopBackOff`.

When such a pod is detected, the reporter fetches the last 100 lines of each
failed/crash-looping container's log and scans them with a two-marker algorithm:

- **SEN line** -- matches `SEN:VFIO:TYPE1:<pciAddress>` to identify which physical
  device the pod was using.
- **RAS error line** -- matches `"name":"RAS::` **and** `"severity":"ERROR"`. When
  found after a SEN line, the PCI address from the SEN line is recorded as
  `DEVICE_STATE_IN_ERROR`.

Example log sequence that triggers an error recording:

```
INFO ... Reusing PfInterface forSEN:VFIO:TYPE1:0000:2e:00.0, usage = 2
ERRR ... {"name":"RAS::PCI::PCIeFailure","severity":"ERROR",...}
```

The in-memory error map is **never cleared** while the process is running. If the
health-checker Pod restarts, the map starts empty and is repopulated only if the
failing workload pod is still present with RAS error lines in its logs.

**Graceful degradation:**

- If the Kubernetes in-cluster config is unavailable (e.g. running outside a
  cluster), `Start()` is never called and `Collect()` returns empty with no
  error -- the other reporters continue to function normally.
- If the Kubernetes API returns `403`/`401` on a `Watch` or `GetLogs` call,
  the reporter logs a warning and permanently disables its retry loop.
  `Collect()` continues to return any errors accumulated before the failure.
- Any other watch error triggers a 5-second back-off before the watch is
  re-established.

**Namespace filtering (security):**

By default the failed pod watcher covers all namespaces. In a multi-tenant cluster this
means a workload pod in any namespace can craft log output with the `SEN:VFIO`
and RAS error markers to cause a healthy device to be recorded as
`DEVICE_STATE_IN_ERROR`, effectively denying it to other workloads on the node.

Restrict the watcher to trusted namespaces using `--failed-log-watcher-limit-namespaces`:

| Flag | Env var | Default | Description |
|---|---|---|---|
| `--failed-log-watcher-limit-namespaces` | -- | *(empty -- all namespaces)* | Comma-separated list of namespaces the failed pod watcher trusts |

Operators running in multi-tenant clusters should always set this to the
namespace(s) where legitimate Spyre workloads run.

See [`enhancements/failed-pod-log-reporter.md`](../enhancements/failed-pod-log-reporter.md)
for the full design specification including RBAC rules and test coverage.

## Pseudo device mode

When `PSEUDO_DEVICE_MODE=1` is set, the hardware reporters (`lspci` and
`cardmgmt`) are replaced by `PseudoReporter`, which returns a fixed set of
synthetic device states without touching any hardware or sidecar. The RAS
reporter is still included so that RAS errors (if the pod watcher is running)
override pseudo-healthy states exactly as they would in production.

Use pseudo device mode for local development, CI pipelines, and testing on
hardware that does not have IBM Spyre cards.

**Simulated devices (non-s390x):**

| Set | PCI addresses | State |
|---|---|---|
| Good PF cards | `0000:1a:00.0` ... `0000:40:00.0` (7 cards) | `ONLINE` |
| Bad PF card | `0000:41:00.0` | `IN_ERROR` |
| VFs | `.1` and `.2` suffixes of each PF address | Same state as parent PF |

**Simulated devices (s390x -- SR-IOV VF only):**

| Set | PCI addresses | State |
|---|---|---|
| Good isolated VFs | `0001:00:00.0` ... `0007:00:00.0` (7 VFs) | `ONLINE` |
| Bad isolated VF | `0008:00:00.0` | `IN_ERROR` |

```bash
export PSEUDO_DEVICE_MODE=1
./spyre-health-checker --enabled-reporters=lspci,cardmgmt
# lspci and cardmgmt are silently replaced by PseudoReporter
```
