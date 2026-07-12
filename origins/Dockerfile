# ── Origin Server Dockerfile ────────────────────────────────────────────────
# Same multi-stage approach as the main Dockerfile, but builds the origin server.
FROM golang:1.23-alpine AS builder
RUN apk add --no-cache git ca-certificates
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /origin ./origins/origin

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /origin /origin
ENTRYPOINT ["/origin"]
