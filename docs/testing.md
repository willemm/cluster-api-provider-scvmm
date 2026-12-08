# Testing

## Running the tests

```sh
make test                              # manifests, generate, fmt, vet, then all tests with coverage (cover.out)
go test ./api/... ./internal/...       # same tests without the make prerequisites
go test ./internal/controllers -run TestWriteVFAT -v   # a single test
```

The unit tests need **no cluster, no kubeconfig and no SCVMM server**. The only
test that needs binaries is the envtest suite (`TestControllers`, Ginkgo): it
starts a local `kube-apiserver` and `etcd` and runs the scaffolded reconciler
specs. `make test` downloads these with `setup-envtest`. When the binaries are
not found (`KUBEBUILDER_ASSETS` unset and no `bin/k8s/...`), the suite is
**skipped** with a message instead of failing, so `go test` works everywhere.
Skipped tests show up as "skipped" in the Azure DevOps test results.

Both the Makefile's envtest version (1.29.0) and the Dockerfile's (1.35.x) were
seen passing.

Do not use `go test -count=N` (N > 1) on the whole package: Ginkgo refuses to
re-run a suite. To repeat only the unit tests use
`go test ./api/... ./internal/... -skip '^TestControllers$' -count=10 -shuffle=on`.

## Test layout

Tests use Go's `testing` package with Gomega assertions; the scaffolded
specs keep using Ginkgo. Tests are next to the code in
[internal/controllers/](../internal/controllers) and [api/v1alpha1/](../api/v1alpha1).

| Area | Test file | What is covered |
| --- | --- | --- |
| Cloud-init images | `helper_filesystem_test.go`, `helper_device_test.go`, `helper_cloudinit_test.go` | ISO9660 and VFAT images are written to memory and read back with small independent parsers (volume label, directory, FAT chains, long file names, checksums); VHD footer and VHDX headers (CRC32C), regions, metadata and BAT; every device type x filesystem combination; hostname template rendering |
| WinRM boundary | `helper_winrmcommand_test.go` | A fake worker replaces the WinRM goroutine, so command formatting, JSON decoding of `VMResult`/`VMIDsResult`/`VMSpecResult`, script and transport errors, quote escaping, and the generated PowerShell function script are tested; also that every script the controllers call exists in `scripts/` |
| Providers | `scvmmprovider_controller_unit_test.go` | Defaults, environment fallbacks, credentials from a secret, registration in the cache (fake Kubernetes client) |
| Machines | `scvmmmachine_helpers_test.go` | Decision helpers (`vmNeedsCloudInit`, `vmNeedsExpandDisks`, ...), disk JSON, VM name allocation from a name pool through the fake WinRM boundary, name release, idempotent VM creation (`reconcileNormal` adopts a VM from an earlier `CreateVM` instead of creating a duplicate, marks new VMs with the owner UID, and does not create when the lookup fails) |
| IP addresses | `helper_ipaddressclaim_test.go` | IPAddressClaim creation, owner references and finalizers, address/gateway propagation, partial fulfilment, conflicting gateways, cleanup |
| API | `scvmmprovider_types_test.go` | Exec host status helpers |
| Scaffolded specs | `*_controller_test.go`, `suite_test.go` | Reconcile on envtest; the provider spec now sets the required `scvmmHost` and asserts the provider is registered |

Fakes: the controller-runtime fake client replaces the Kubernetes API, and
`fakeWinrmWorker` replaces SCVMM. There are no mocks inside the code under test.

One production change was needed to make the package testable: the kubeconfig
used to patch the provider status is now loaded when the status is updated
(`config.GetConfig()`), not at package initialisation (`config.GetConfigOrDie()`),
which terminated the process when no kubeconfig existed, for example in a build
container. The manager itself still requires a kubeconfig/in-cluster config.

## Coverage

Measured with `-coverpkg=./api/...,./internal/...`, excluding generated
`zz_generated*` files:

| | Statement coverage |
| --- | --- |
| Before (scaffold tests only; 1 of 4 specs failing) | 4.5% |
| Now (`go tool cover`) | 45.7% |
| Now, Cobertura line rate published by the pipelines | 43.5% |

Reasonably covered: the cloud-init image writers (mostly above 90%), IP address
claims, name pool allocation and release, provider defaults, WinRM command
handling.

**Not covered** (and why):

- `reconcileNormal`, `createVM`, `expandDisks`, `reconcileDelete` and the other
  machine state-machine steps, `claimPersistentDisk`, persistent disk share access:
  they combine WinRM, SMB and Kubernetes state. The WinRM boundary is now
  fakeable, but these flows still need scenario tests.
- `writeCloudInit`: dials an SMB share. Metadata and network-config generation are
  inside it and are untested.
- `doWinrmWork` and the connection helpers: need a real WinRM endpoint.
- `SetupWithManager`, `cmd/main.go`, `hack/`, `test/utils`: wiring code.
- The PowerShell scripts in `scripts/`: only their presence is checked.
- `test/e2e` needs a Kind cluster plus Prometheus operator and cert-manager and is
  not run by CI.

The percentage is a result, not a goal; it will rise as such scenarios are added.

## Issues found while writing tests

Writing the tests exposed these bugs, which are fixed and covered by tests:

1. `renderHostname`: the built-in fallback template (used when `spec.hostname` is
   empty) had a stray `)` in its regular expression and always failed. The CRD
   default normally fills the field, which hid the problem.
2. `ScvmmProviderReconciler.getProvider` wrapped API errors with `%v`, so
   `apierrors.IsNotFound` in `Reconcile` never matched: deleting a provider
   returned an error and left it in the `winrmProviders` cache. It now uses `%w`.
3. `escapeSingleQuotesArray` repeated the first element and dropped the last one.
   It is currently unused.
4. `ScvmmMachineSpec.CopyNonZeroTo` (used for the result of the `AddVMSpec`
   script, which custom `extraFunctions` can override) copied disks only when they
   were already equal, and compared disks and memory by pointer, so equal values
   always counted as a change. It now copies differing disks and compares by value.
5. The `cloudInit.fileSystem` API documentation claimed a default of `vfat`; the
   code defaults to `iso9660`. The documentation (and generated CRD) now says
   `iso9660`; the behavior is unchanged.
