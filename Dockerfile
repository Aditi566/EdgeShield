# ── GoEdge Dockerfile ───────────────────────────────────────────────────────
#
# WHY MULTI-STAGE BUILD?
# Stage 1 (builder): Uses the full Go toolchain image (~800MB) to compile the binary
# Stage 2 (runtime): Copies only the compiled binary into a tiny base image (~5MB)
#
# Result: the final Docker image is ~10MB instead of ~800MB.
# This is critical for fast deployments and reduced attack surface.
# ────────────────────────────────────────────────────────────────────────────

# ── Stage 1: Build ──────────────────────────────────────────────────────────
# golang:1.23-alpine is the official Go image. Alpine Linux is a minimal distro.
FROM golang:1.23-alpine AS builder

# Install git (needed by some go modules) and ca-certificates (for HTTPS)
RUN apk add --no-cache git ca-certificates

WORKDIR /build

# Copy go.mod and go.sum FIRST, then download dependencies.
# WHY? Docker caches each layer. If only source changes (not deps),
# Docker reuses the cached 'go mod download' layer → much faster rebuilds.
COPY go.mod go.sum ./
RUN go mod download

# Now copy source and build
COPY . .

# Build flags:
#   -ldflags="-s -w"    strip debug info → smaller binary
#   -o /goedge          output path
#   CGO_ENABLED=0       disable C bindings → fully static binary (no libc needed)
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /goedge ./cmd/goedge

# ── Stage 2: Runtime ────────────────────────────────────────────────────────
# scratch is the absolute minimal base — literally an empty filesystem.
# Our statically compiled Go binary runs fine with no OS libraries.
FROM scratch

# Copy TLS certificates from builder (needed if GoEdge makes HTTPS requests to origins)
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

# Copy only the compiled binary
COPY --from=builder /goedge /goedge

EXPOSE 8080

ENTRYPOINT ["/goedge"]
