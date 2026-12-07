# syntax=docker/dockerfile:1

# ---- build stage ------------------------------------------------------------
# Runs on the build machine's own platform and cross-compiles, so the Go
# toolchain never runs under emulation when the target is another arch.
# Pinned by digest; keep the tag equal to go.mod's toolchain line.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

# The image only bootstraps the build: go.mod's toolchain line picks the
# compiler, fetched and checksum-verified by the go command, so a Go patch
# release does not wait for a base image.
ENV GOTOOLCHAIN=auto

WORKDIR /src

# Cache module downloads independently of source edits.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# No cgo dependencies, so CGO_ENABLED=0 gives a static binary that drops
# straight into distroless.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/hostthisd ./cmd/hostthisd

# ---- runtime stage ----------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

# Distroless ships /etc/passwd with `nonroot` (uid 65532). The data
# dir must be writable by that user; `make data-dir-perms` chowns the
# host dir compose mounts.
WORKDIR /app

COPY --from=build /out/hostthisd /app/hostthisd
COPY web/landing.html /app/web/landing.html
COPY web/llms.txt /app/web/llms.txt
COPY web/apps.html /app/web/apps.html

EXPOSE 2222 8080

# Default config - operator overrides via flags or HOSTTHIS_* envs.
ENV HOSTTHIS_DATA_DIR=/var/lib/hostthis \
    HOSTTHIS_SSH_ADDR=:2222 \
    HOSTTHIS_HTTP_ADDR=:8080 \
    HOSTTHIS_LANDING=/app/web/landing.html

USER nonroot:nonroot

ENTRYPOINT ["/app/hostthisd"]
