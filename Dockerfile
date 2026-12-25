# Build the manager binary.
# Set BASE_IMAGE to use a different registry. Example: docker.io/library/golang:1.26
ARG BASE_IMAGE=golang:1.26
FROM ${BASE_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go module manifests.
COPY go.mod go.mod
COPY go.sum go.sum
# Cache dependencies before you copy the source code.
# Then source changes do not remove the downloaded layer.
# This reduces repeated downloads.
RUN go mod download

# Copy the Go source. The .dockerignore file filters the files.
COPY . .

# GOARCH has no default value.
# Docker sets the target platform from the host that runs the command.
# Example: run make docker-build on a local Apple Silicon M1 host.
# Then BUILDPLATFORM is linux/arm64.
# On Apple x86, BUILDPLATFORM is linux/amd64.
# Keep GOARCH empty.
# Then the container and its binary use the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o manager cmd/main.go

# Use distroless as the small base image for the manager binary.
# See https://github.com/GoogleContainerTools/distroless for more details.
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
