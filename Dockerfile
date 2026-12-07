# Build the manager binary
FROM golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY cmd/main.go cmd/main.go
COPY api/ api/
COPY internal/controllers/ internal/controllers/

# Build
# the GOARCH has not a default value to allow the binary be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o manager cmd/main.go

# Unit tests, used by the pipeline (see `buildTests` in azure-pipelines.yml).
# This stage is not part of the image: `docker build` without --target builds the last stage.
FROM golang:1.27 AS test-run
# Kubernetes version of the kube-apiserver/etcd binaries for the envtest suite
ARG ENVTEST_K8S_VERSION=1.35.x
WORKDIR /workspace
RUN go install gotest.tools/gotestsum@v1.13.0 \
 && go install github.com/boumenot/gocover-cobertura@v1.4.0 \
 && go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY internal/ internal/
COPY config/crd/bases/ config/crd/bases/
COPY scripts/ scripts/
# Failing tests must not fail the docker build, otherwise no reports could be exported;
# the pipeline fails when it publishes the test results instead.
# The envtest suite skips itself when the binaries can't be downloaded.
RUN mkdir /out \
 && echo "mode: atomic" > /out/coverage.raw \
 && export KUBEBUILDER_ASSETS="$(setup-envtest use "${ENVTEST_K8S_VERSION}" --bin-dir /envtest -p path || true)" \
 && (gotestsum --junitfile /out/junit.xml --format testname -- \
      -covermode=atomic -coverprofile=/out/coverage.raw -coverpkg=./api/...,./internal/... ./api/... ./internal/... || true)
# Generated code would only distort the coverage numbers
RUN grep -v 'zz_generated' /out/coverage.raw > /out/coverage.out \
 && gocover-cobertura < /out/coverage.out > /out/coverage.xml

# Only the reports, exported by the pipeline with `docker build --target test-results --output -`
FROM scratch AS test-results
COPY --from=test-run /out/junit.xml /out/coverage.xml /

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot
ENV SCRIPT_DIR=/scripts
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532
COPY scripts/ scripts/

ENTRYPOINT ["/manager"]
