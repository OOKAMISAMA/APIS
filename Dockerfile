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

ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG BUILD_TIME=""
ARG INCLUDE_AGENTS=false
ARG PREBUILT_DOWNLOADS_DIR=""
ARG TARGETOS
ARG TARGETARCH

RUN mkdir -p /out/downloads /out/data && \
    CLEAN_VERSION="${VERSION#v}" && \
    BUILDINFO_PKG="github.com/OOKAMISAMA/APIS/internal/buildinfo" && \
    BUILD_LDFLAGS="-s -w -X ${BUILDINFO_PKG}.Version=${CLEAN_VERSION} -X ${BUILDINFO_PKG}.GitCommit=${GIT_COMMIT} -X ${BUILDINFO_PKG}.BuildTime=${BUILD_TIME}" && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
      go build -trimpath -tags embed_web -ldflags="${BUILD_LDFLAGS}" \
      -o /out/apis-server ./cmd/server

RUN --mount=type=bind,source=.,target=/buildctx,readonly \
    set -eu; \
    if [ -n "${PREBUILT_DOWNLOADS_DIR}" ]; then \
      case "${PREBUILT_DOWNLOADS_DIR}" in \
        /*|*..*) echo "ERROR: PREBUILT_DOWNLOADS_DIR must be a safe relative path" >&2; exit 1 ;; \
      esac; \
      SRC_DIR="/buildctx/${PREBUILT_DOWNLOADS_DIR}"; \
      if [ ! -d "${SRC_DIR}" ]; then \
        echo "ERROR: PREBUILT_DOWNLOADS_DIR (${PREBUILT_DOWNLOADS_DIR}) not found in build context" >&2; \
        exit 1; \
      fi; \
      for f in apis-agent-linux-amd64 apis-agent-linux-arm64 agent-manifest.json SHA256SUMS SHA256SUMS.sig; do \
        if [ ! -f "${SRC_DIR}/${f}" ]; then \
          echo "ERROR: required signed release asset missing: ${SRC_DIR}/${f}" >&2; \
          exit 1; \
        fi; \
        cp "${SRC_DIR}/${f}" "/out/downloads/${f}"; \
      done; \
      if [ -f "${SRC_DIR}/install-agent.sh" ]; then \
        cp "${SRC_DIR}/install-agent.sh" "/out/downloads/install-agent.sh"; \
        chmod 0755 "/out/downloads/install-agent.sh"; \
      fi; \
      chmod 0755 /out/downloads/apis-agent-linux-amd64 /out/downloads/apis-agent-linux-arm64; \
      (cd /out/downloads && sha256sum -c SHA256SUMS); \
    elif [ "${INCLUDE_AGENTS}" = "true" ]; then \
      CLEAN_VERSION="${VERSION#v}"; \
      BUILDINFO_PKG="github.com/OOKAMISAMA/APIS/internal/buildinfo"; \
      BUILD_LDFLAGS="-s -w -X ${BUILDINFO_PKG}.Version=${CLEAN_VERSION} -X ${BUILDINFO_PKG}.GitCommit=${GIT_COMMIT} -X ${BUILDINFO_PKG}.BuildTime=${BUILD_TIME}"; \
      CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
        go build -trimpath -ldflags="${BUILD_LDFLAGS}" \
        -o /out/downloads/apis-agent-linux-amd64 ./cmd/agent; \
      CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
        go build -trimpath -ldflags="${BUILD_LDFLAGS}" \
        -o /out/downloads/apis-agent-linux-arm64 ./cmd/agent; \
      (cd /out/downloads && \
        AMD64_SHA=$(sha256sum apis-agent-linux-amd64 | awk '{print $1}') && \
        ARM64_SHA=$(sha256sum apis-agent-linux-arm64 | awk '{print $1}') && \
        AMD64_SIZE=$(wc -c < apis-agent-linux-amd64 | tr -d '[:space:]') && \
        ARM64_SIZE=$(wc -c < apis-agent-linux-arm64 | tr -d '[:space:]') && \
        printf '{\n  "schema_version": 1,\n  "version": "%s",\n  "git_commit": "%s",\n  "build_time": "%s",\n  "assets": [\n    {\n      "os": "linux",\n      "arch": "amd64",\n      "filename": "apis-agent-linux-amd64",\n      "size_bytes": %s,\n      "sha256": "%s"\n    },\n    {\n      "os": "linux",\n      "arch": "arm64",\n      "filename": "apis-agent-linux-arm64",\n      "size_bytes": %s,\n      "sha256": "%s"\n    }\n  ]\n}\n' \
          "${CLEAN_VERSION}" "${GIT_COMMIT}" "${BUILD_TIME}" "${AMD64_SIZE}" "${AMD64_SHA}" "${ARM64_SIZE}" "${ARM64_SHA}" > agent-manifest.json && \
        sha256sum apis-agent-linux-amd64 apis-agent-linux-arm64 agent-manifest.json > SHA256SUMS && \
        sha256sum -c SHA256SUMS); \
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
