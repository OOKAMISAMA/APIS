# syntax=docker/dockerfile:1

ARG NODE_IMAGE=node:22-alpine
ARG GO_IMAGE=golang:1.26-alpine

# ==============================================================================
# Stage 1: Build React 18 + Vite production SPA bundle (native on build host)
# ==============================================================================
FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS web-builder

WORKDIR /src/web

COPY web/package.json web/package-lock.json ./
RUN npm ci

COPY web/ ./
RUN npm run build

# ==============================================================================
# Stage 2: Build stripped static apis-server (with go:embed web/dist)
#          and optionally dual-arch Linux Agents when INCLUDE_AGENTS=true
# ==============================================================================
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS go-builder

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY scripts/ ./scripts/
COPY web/embed_dist.go web/embed_stub.go ./web/
COPY --from=web-builder /src/web/dist ./web/dist

ARG VERSION=1.0.0
ARG INCLUDE_AGENTS=false
ARG TARGETOS
ARG TARGETARCH

RUN mkdir -p /out/downloads /out/data && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
      go build -trimpath -tags embed_web -ldflags="-s -w" \
      -o /out/apis-server ./cmd/server && \
    if [ "${INCLUDE_AGENTS}" = "true" ]; then \
      CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
        go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=${VERSION}" \
        -o /out/downloads/apis-agent-linux-amd64 ./cmd/agent && \
      CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
        go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=${VERSION}" \
        -o /out/downloads/apis-agent-linux-arm64 ./cmd/agent && \
      (cd /out/downloads && sha256sum apis-agent-linux-amd64 apis-agent-linux-arm64 > SHA256SUMS); \
    fi

# ==============================================================================
# Stage 3: Minimal scratch runtime image (< 30MB in default slim mode)
# ==============================================================================
FROM scratch

COPY --from=go-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=go-builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=go-builder /out/apis-server /usr/local/bin/apis-server
COPY --from=go-builder /out/downloads /app/downloads
COPY --from=go-builder /out/data /data

ENV APIS_LISTEN_ADDR=":8080" \
    APIS_DB_PATH="/data/apis.db" \
    APIS_DOWNLOADS_DIR="/data/downloads"

VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/apis-server", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/apis-server"]
