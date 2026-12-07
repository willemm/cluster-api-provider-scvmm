# Continuous integration

There are two CI setups: Azure Pipelines (internal build, image push and deployment) and
GitHub Actions (tests for the upstream repository on GitHub). Both run the same tests.

## Azure Pipelines

[azure-pipelines.yml](../azure-pipelines.yml) has two modes, selected at compile
time with `Build.Reason`:

| Run | Triggered by | What runs |
| --- | --- | --- |
| Pull request | Branch policy "Build validation" (see below) | Only the unit tests. No image push, no GitOps publish, no deployment. |
| Everything else | `master`, `feat/*`, tags | The shared `docker-build-deploy.yml` template from `Stater/devops-pipelines` as before, now with the unit tests as `buildTests`: tests run first and gate the image build and push. |

## How the tests run

The [Dockerfile](../Dockerfile) has a `test-results` target (built from a
`test-run` stage placed *before* the final image stage, so a plain
`docker build .` still produces the same image):

1. installs `gotestsum` and `gocover-cobertura` (pinned) and `setup-envtest`;
2. downloads envtest binaries (`ENVTEST_K8S_VERSION` build arg, default `1.35.x`);
   if that fails the envtest suite skips itself and the unit tests still run;
3. runs `gotestsum` over `./api/...` and `./internal/...` with coverage, and
   **does not fail the docker build** on test failures, so the reports can be exported;
4. converts the coverage profile (without generated files) to Cobertura XML;
5. `test-results` is a `scratch` stage with only `junit.xml` and `coverage.xml`.

The pipeline exports these files and publishes them with `PublishTestResults@2`
(JUnit, `failTaskOnFailedTests: true`) and `PublishCodeCoverageResults@2`
(Cobertura). Both publish steps run even when tests failed; the test results step
then fails the job, which is what makes a failing test fail the pipeline (and,
in regular builds, skips the image build and push).

The shared template's `buildTests` option does exactly this export and
publishing, so it is reused for regular builds. For pull requests the template is
unsuitable, because it unconditionally pushes a `SNAPSHOT` image, publishes a
GitOps version and checks the ArgoCD deployment for every non-tag run. The pull
request stage therefore repeats the template's test steps with native tasks.

### Reproduce locally

```sh
docker build . --target test-results --output type=local,dest=out/   # out/junit.xml, out/coverage.xml
```

## Pull requests and Renovate

**YAML alone does not make pull requests run this pipeline.** For Azure Repos
Git the `pr:` trigger is not supported; PR validation needs a branch policy:

1. Azure DevOps > Project settings > Repositories > `cluster-api-provider-scvmm` >
   Policies > Branch policies > `master`.
2. Add **Build validation**: select this pipeline, trigger *Automatic*, policy
   requirement *Required* (so failing tests block the merge), set a build expiration
   that suits you.
3. Make sure the pipeline (and `Stater/devops-pipelines`, for regular runs) can be
   used by that policy.

With the policy in place any PR, including those from Renovate, runs the
`PullRequestTests` stage. The branch triggers in the YAML do not cover
`renovate/*` branches, which is intended: pushing a Renovate branch alone runs
nothing; only the PR validation does.

Renovate itself: [renovate.json](../renovate.json) contains only the schema line.
Whether the Renovate bot is enabled for this repository, and with which settings,
is not visible from this repository.

## GitHub Actions

[.github/workflows/test.yml](../.github/workflows/test.yml) runs on pushes to
`master` and on pull requests targeting `master`. It does not build or push
images; that stays in the existing `docker-*.yml` workflows.

| Job | What it does |
| --- | --- |
| `test` | `gofmt` check, `go vet`, downloads envtest binaries (`ENVTEST_K8S_VERSION`, default `1.35.x`), runs all tests with `gotestsum` and coverage, writes JUnit and Cobertura reports, shows the coverage in the job summary and uploads the reports as the `test-reports` artifact (also when tests fail). Failing tests fail the job. |
| `generated` | Runs `make manifests generate` and fails if CRDs, RBAC or deepcopy code are out of date. |

The Go version (`GO_VERSION`) should be kept in line with the `golang` image in
the [Dockerfile](../Dockerfile). To make the tests block merging on GitHub, mark
the `test` and `generated` checks as required in the branch protection rules of
`master` (a repository setting; it cannot be configured from the workflow).

The workflow was linted with `actionlint` and its `run:` steps were executed
locally, but it has **not been run on GitHub**.

## Not verified

- The updated pipeline has **not been run in Azure DevOps** and the YAML was not
  validated by Azure DevOps (no access from the authoring environment). It was
  checked for YAML syntax, the template source was read, and the template's
  export command and the Docker target were run locally, including failing-test and
  compile-error cases.
- Publication of the test results and coverage in the Azure DevOps UI, and the
  `PublishCodeCoverageResults@2` handling of the Cobertura report (file names are
  relative to the repo root, `pathToSources` is `$(Build.SourcesDirectory)`).
- That the build agents (`Docker Linux` pool) can reach the Go module proxy and
  GitHub (for the `go install` tool downloads and the envtest binaries). If
  the envtest download is blocked, the envtest suite is skipped and shows as
  skipped in the results. `buildArgs` passes `GOPROXY` but the Dockerfile does not
  declare that argument, as before.
- That the branch policy exists or works as described.
