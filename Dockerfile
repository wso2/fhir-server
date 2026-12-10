# Build on the native builder arch and cross-compile to the target platform via
# GOOS/GOARCH — far faster than emulating the whole toolchain under QEMU when
# building multi-arch images with buildx.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:e48d0fb2a2d1aa6959b08cc4424ac6ec0f166af3812b6beec13b56dfc401c674 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Set by buildx for the target platform; TARGETARCH is empty for a plain
# `docker build` without buildkit, in which case go builds for the native arch.
ARG TARGETOS
ARG TARGETARCH
# Release version stamped into the binary, matching the release workflow's
# ldflags. Left empty by default so the version package falls back to the
# embedded version.txt file (a plain `docker build` stays correct).
ARG VERSION=
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath \
      -ldflags="-s -w -X github.com/wso2/fhir-server/internal/version.Version=${VERSION}" \
      -o fhir-server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot@sha256:d093aa3e30dbadd3efe1310db061a14da60299baff8450a17fe0ccc514a16639
COPY --from=builder /app/fhir-server /fhir-server
EXPOSE 9090
USER nonroot:nonroot
ENTRYPOINT ["/fhir-server"]
