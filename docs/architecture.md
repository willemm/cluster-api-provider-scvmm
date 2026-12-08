# Architecture

This document describes how the provider works, based on reading the source
code. Items that could not be confirmed are listed under
[Assumptions and open points](#assumptions-and-open-points).

## Overview

```
Cluster API core ──► ScvmmCluster / ScvmmMachine controllers ──► WinRM worker ──► SCVMM server
                              │                                        │             (PowerShell scripts/*.ps1)
                              ├─► ScvmmNamePool (VM names)             └─► (optional) jump hosts
                              ├─► IPAddressClaim (IPAM provider)
                              ├─► ScvmmPersistentDisk(Pool)
                              └─► SMB library share ◄── cloud-init image (ISO / VFAT / VHD / VHDX)
```

The manager ([cmd/main.go](../cmd/main.go)) registers four controllers from
[internal/controllers/](../internal/controllers):

| Controller | Resource | What it does |
| --- | --- | --- |
| `ScvmmProviderReconciler` | `ScvmmProvider` | Resolves defaults and credentials and caches the provider in memory for the WinRM workers |
| `ScvmmClusterReconciler` | `ScvmmCluster` | Copies failure domains to the status and marks the cluster provisioned |
| `ScvmmMachineReconciler` | `ScvmmMachine` | Creates, configures, starts and deletes the VM; the bulk of the logic |
| `ScvmmPersistentDiskReconciler` | `ScvmmPersistentDisk` | Reconciles persistent disk resources (see [PERSISTENT_DISK.md](../PERSISTENT_DISK.md)) |

`--machine-concurrency` and `--cluster-concurrency` default to 1. The code starts
a single WinRM worker (`CreateWinrmWorkers(1)`); a comment in `main.go` says this
is because of an NTLM concurrency issue.

## ScvmmProvider and configuration

An `ScvmmProvider` holds the SCVMM host, an optional secret with `username` and
`password` keys, optional `execHosts` (jump hosts to run the scripts on),
timeouts, extra PowerShell functions and the cloud-init settings. Defaults are
resolved in `getProvider` ([scvmmprovider_controller.go](../internal/controllers/scvmmprovider_controller.go)):

| Setting | Spec field | Fallback environment variable | Final default |
| --- | --- | --- | --- |
| SCVMM host | `scvmmHost` | `SCVMM_HOST` | none, required |
| Exec host | `execHost` / `execHosts` | `SCVMM_EXECHOST` | the SCVMM host |
| Library share | `cloudInit.libraryShare` | `SCVMM_LIBRARY` | `ISOs\cloud-init` |
| Username | secret key `username` | `SCVMM_USERNAME` | empty |
| Password | secret key `password` | `SCVMM_PASSWORD` | empty |

Other environment variables: `SCRIPT_DIR` (directory with the `*.ps1` scripts;
`/scripts` in the container image) and `EXTRA_DEBUG` (log WinRM command lines
and output).

## WinRM and PowerShell

[helper_winrmcommand.go](../internal/controllers/helper_winrmcommand.go)
contains the SCVMM boundary:

- Controllers call `sendWinrmCommand`, `sendWinrmCommandWithErrorResult` or
  `sendWinrmSpecCommand`. These put a command line on a channel that is served by
  the WinRM worker goroutine.
- A worker keeps a connection open, connects to the SCVMM server (optionally via
  an exec host), sends every script in `SCRIPT_DIR` (plus the provider's
  `extraFunctions`) as a PowerShell function, then runs the requested function.
  Provider `env` values and credentials are exported as `${env:NAME}` variables.
- Scripts return JSON. It is decoded into `VMResult`, `VMIDsResult` or
  `VMSpecResult`; a non-empty `Error` field becomes a `ScriptError`.
- Values interpolated into command lines go through `escapeSingleQuotes` so that
  they cannot terminate the PowerShell string.
- Provider status (`execHosts`) is written with a server-side apply patch. The
  kubeconfig for that is loaded when the status is updated; a failure to load it
  is logged and does not stop the command.
- Prometheus metrics: `winrm_calls_total`, `winrm_calls_errors_total` and
  `winrm_calls_duration_seconds`.

## Machine lifecycle

`reconcileNormal` in [scvmmmachine_controller.go](../internal/controllers/scvmmmachine_controller.go)
is a step-wise state machine; each step either does one action and returns, or
falls through to the next:

1. Claim persistent disks from their pool, so `CreateVM` can attach them.
2. Look up the VM in SCVMM (`GetVM`). If it does not exist yet: set the VM name
   (`spec.vmName`, or from a `ScvmmNamePool`), check with `FindVMByOwner`
   whether an earlier `CreateVM` already made a VM for this machine (and adopt
   it if so), create or update `IPAddressClaim`s, optionally pre-add cloud-init
   (only for `scsi` devices), then `CreateVM`.
3. If it exists: update persistent disk resources, reconcile IP address claims
   and wait while SCVMM reports `UnderCreation` / `UnderUpdate`.
4. Apply static IP address pools, expand or add disks.
5. While the VM is `PowerOff`: add the VM spec (`AddVMSpec`), wait until all IP
   addresses are known, write the cloud-init image and attach it, set tag and
   custom properties, then `StartVM`.
6. Wait for `Running`, then copy the IPv4 addresses and hostname to the machine
   status and mark it provisioned.

Deletion detaches persistent disks first, runs `RemoveVM`, releases the name in
the name pool, removes the finalizers from the IP address claims and finally the
machine finalizer.

## Idempotent VM creation

SCVMM accepts several VMs with the same name, and the result of `CreateVM` can
get lost (WinRM timeout, script error after the job was submitted, failed patch
of `spec.id`). To avoid creating a new VM on every retry, `CreateVM` appends
`[capi-scvmm: <namespace>/<name> uid:<ScvmmMachine UID>]` to the VM description,
on its own line below any `vmOptions.description`. Before creating, `FindVMByOwner` looks for a VM with
that name and marker. A match is adopted (its id is stored in `spec.id`); more
than one match, or a failing lookup, is an error and nothing is created. VMs
created by older versions have no marker and are not adopted. Custom
`extraFunctions` overriding `GetVM` should not hide errors as "not found".

## VM names

A `ScvmmNamePool` defines ranges (`start`, optional `end`, optional `postfix`).
`generateVMName` increments the range start like a counter
(`incrementString`: digits stay digits, letters stay letters, carries move to the
left), skips names owned by other machines and names that already exist in SCVMM
(`GetVMIDsByName`), and records ownership and counts in the pool status.

## IP addresses

Network devices can list `addressesFromPools`. For every pool reference an
`IPAddressClaim` is created (named `<machine>-<device index>-<pool index>`, owned
by the machine, annotated with the rendered hostname and DNS zone). Once the IPAM
provider fulfils the claim, the address, prefix and gateway are copied into the
machine spec as `address/prefix`. Pools of one device must agree on the gateway.

## Cloud-init media

[helper_cloudinit.go](../internal/controllers/helper_cloudinit.go) writes
`meta-data`, `user-data` and (when networking is configured) `network-config` to
a file on the SCVMM library share over SMB (port 445, NTLM). Two handler tables
select the image format:

| `cloudInit.deviceType` | File extension | Writer |
| --- | --- | --- |
| empty, `dvd` | `.iso` | filesystem written directly |
| `floppy` | `.vfd` | filesystem written directly |
| `scsi`, `ide` | `.vhdx` | VHDX container around the filesystem |
| `vhd` | none | VHD footer around the filesystem; registered, but has no file extension mapping |

| `cloudInit.fileSystem` | Writer |
| --- | --- |
| empty, `iso9660` | [helper_iso9660.go](../internal/controllers/helper_iso9660.go), label `cidata` |
| `vfat` | [helper_vfat.go](../internal/controllers/helper_vfat.go), FAT12/16, label `cidata`, long file names |

The hostname is rendered from `spec.hostname`, a Go template with the
[sprig](https://masterminds.github.io/sprig/) functions, evaluated against the
machine as JSON (for example `{{ .spec.vmName }}.{{ .spec.networking.domain }}`).

## Assumptions and open points

- The PowerShell scripts, WinRM/NTLM connections, SMB access and real
  SCVMM/Hyper-V hosts are **not exercised by any automated test**. The behavior
  described here was read from the code, not verified against a live
  environment.
- Deployment specifics beyond what is in [azure-pipelines.yml](../azure-pipelines.yml)
  (ArgoCD application `capi-infrastructure-scvmm-test` on cluster `capitest`,
  GitOps branch `so`) are not documented in this repository.
- The `Makefile` and `.github/workflows` come from the upstream project
  (`ghcr.io/willemm/...`); whether they are still used here is unknown.
- Persistent disk handling is partly a design note, see [PERSISTENT_DISK.md](../PERSISTENT_DISK.md).
