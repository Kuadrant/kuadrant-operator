# Extract the wasm-shim binary (platform-independent) from the OCI image
ARG WASM_SHIM_IMAGE=quay.io/kuadrant/wasm-shim:latest
FROM ${WASM_SHIM_IMAGE} AS wasm-shim

# Build the manager binary
FROM --platform=$BUILDPLATFORM registry.access.redhat.com/ubi9/go-toolset:1.27 AS builder
# Build with the image's Red Hat Go (same ubi9 go-toolset as the downstream build).
# GOTOOLCHAIN=local stops Go from downloading an upstream toolchain; the build
# fails if go.mod requires a newer Go than the image provides.
ENV GOTOOLCHAIN=local

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY cmd/ cmd/
COPY api/ api/
COPY internal/ internal/
COPY pkg/ pkg/

# Set environment variables for cross-compilation
ARG TARGETARCH

# Build

ARG GIT_SHA
ARG DIRTY
ARG VERSION
ARG WITH_EXTENSIONS=true
ARG EXTRA_EXTENSIONS=""

ENV GIT_SHA=${GIT_SHA:-unknown}
ENV DIRTY=${DIRTY:-unknown}
ENV VERSION=${VERSION:-unknown}

# Kuadrant Operator
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -ldflags "-X main.version=${VERSION} -X main.gitSHA=${GIT_SHA} -X main.dirty=${DIRTY}" -o manager cmd/main.go

# Conditionally build extensions
RUN mkdir -p extensions
RUN if [ "$WITH_EXTENSIONS" = "true" ]; then \
    echo "Building extensions..." && \
    mkdir -p extensions/oidc-policy && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -o extensions/oidc-policy/oidc-policy cmd/extensions/oidc-policy/main.go && \
    mkdir -p extensions/plan-policy && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -o extensions/plan-policy/plan-policy cmd/extensions/plan-policy/main.go && \
    mkdir -p extensions/telemetry-policy && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -o extensions/telemetry-policy/telemetry-policy cmd/extensions/telemetry-policy/main.go; \
    else \
    echo "Skipping extensions build"; \
    fi

# Build additional extensions specified via EXTRA_EXTENSIONS (space-separated list of directory names under cmd/extensions/)
RUN set -e; \
    for ext in $EXTRA_EXTENSIONS; do \
      echo "Building extra extension: $ext"; \
      mkdir -p "extensions/$ext"; \
      CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
        go build -a -o "extensions/$ext/$ext" "cmd/extensions/$ext/main.go"; \
    done

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
COPY --from=builder /workspace/extensions /extensions
COPY --from=wasm-shim /plugin.wasm /wasm/plugin.wasm
COPY component-charts/ /charts/

# Quay image expiry
ARG QUAY_IMAGE_EXPIRY
ENV QUAY_IMAGE_EXPIRY=${QUAY_IMAGE_EXPIRY:-never}
LABEL quay.expires-after=$QUAY_IMAGE_EXPIRY

ENTRYPOINT ["/manager"]
