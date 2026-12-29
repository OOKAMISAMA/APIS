.PHONY: security-regression test build-server build-server-embed build-agent lint-install-script redline-audit verify-all

VERSION ?= dev
GIT_COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BUILDINFO_PKG := github.com/OOKAMISAMA/APIS/internal/buildinfo
BUILD_LDFLAGS := -s -w -X $(BUILDINFO_PKG).Version=$(VERSION) -X $(BUILDINFO_PKG).GitCommit=$(GIT_COMMIT) -X $(BUILDINFO_PKG).BuildTime=$(BUILD_TIME)
SERVER_OUT ?= dist/apis-server
AGENT_OUT_DIR ?= dist/downloads

# One-command trigger for Audit Section 7.2 (all 6 categories + F-07) + AGENTS.md static redlines
security-regression: redline-audit lint-install-script
	go test -v -race -count=1 -run TestSecurityRegression ./...

# Full repository unit & integration tests with race detector
test:
	go test -race -count=1 ./...

# Validate POSIX sh and bash syntax for install-agent.sh
lint-install-script:
	sh -n scripts/install-agent.sh
	bash -n scripts/install-agent.sh

# AGENTS.md static security redline checks (must all return zero matches)
# Note: guard regexp check targets Go "regexp" package imports and package-qualified
# calls (regexp.*) so CLI flag string literals like "--regexp" in l1.go do not false-positive.
redline-audit:
	@if git grep -nE '^[[:space:]]*(import[[:space:]]+)?([a-zA-Z0-9_.]+[[:space:]]+)?"regexp"[[:space:]]*$$|[^a-zA-Z0-9_-]regexp\.' -- internal/server/guard/ internal/guard/; then \
		echo "ERROR: regexp is forbidden in AST guard packages"; exit 1; \
	fi
	@if git grep -n '"crypto/tls"\|"net/http"' -- internal/agent/relay/ ':!internal/agent/relay/*_test.go'; then \
		echo "ERROR: crypto/tls and net/http are forbidden in L4 blind relay production code"; exit 1; \
	fi
	@if git grep -nE 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/; then \
		echo "ERROR: dangerouslySetInnerHTML is forbidden in web/src"; exit 1; \
	fi

# Build apis-server (API-only binary without embedded web/dist; suited for split frontend/dev builds)
build-server:
	mkdir -p $(dir $(SERVER_OUT))
	CGO_ENABLED=0 go build -trimpath -ldflags="$(BUILD_LDFLAGS)" -o $(SERVER_OUT) ./cmd/server

# Build single-binary apis-server with embedded web/dist static assets (requires prior `cd web && npm run build`)
build-server-embed:
	mkdir -p $(dir $(SERVER_OUT))
	CGO_ENABLED=0 go build -tags embed_web -trimpath -ldflags="$(BUILD_LDFLAGS)" -o $(SERVER_OUT) ./cmd/server

# Static CGO_ENABLED=0 cross-compilation for Linux amd64 & arm64 agents
build-agent:
	mkdir -p $(AGENT_OUT_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -trimpath -ldflags="$(BUILD_LDFLAGS)" \
		-o $(AGENT_OUT_DIR)/apis-agent-linux-amd64 ./cmd/agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
		go build -trimpath -ldflags="$(BUILD_LDFLAGS)" \
		-o $(AGENT_OUT_DIR)/apis-agent-linux-arm64 ./cmd/agent
	cd $(AGENT_OUT_DIR) && \
		CLEAN_VER="$(VERSION)"; CLEAN_VER="$${CLEAN_VER#v}"; \
		AMD64_SHA=$$(sha256sum apis-agent-linux-amd64 | awk '{print $$1}'); \
		ARM64_SHA=$$(sha256sum apis-agent-linux-arm64 | awk '{print $$1}'); \
		AMD64_SIZE=$$(wc -c < apis-agent-linux-amd64 | tr -d '[:space:]'); \
		ARM64_SIZE=$$(wc -c < apis-agent-linux-arm64 | tr -d '[:space:]'); \
		printf '{\n  "schema_version": 1,\n  "version": "%s",\n  "git_commit": "%s",\n  "build_time": "%s",\n  "assets": [\n    {\n      "os": "linux",\n      "arch": "amd64",\n      "filename": "apis-agent-linux-amd64",\n      "size_bytes": %s,\n      "sha256": "%s"\n    },\n    {\n      "os": "linux",\n      "arch": "arm64",\n      "filename": "apis-agent-linux-arm64",\n      "size_bytes": %s,\n      "sha256": "%s"\n    }\n  ]\n}\n' \
			"$$CLEAN_VER" "$(GIT_COMMIT)" "$(BUILD_TIME)" "$$AMD64_SIZE" "$$AMD64_SHA" "$$ARM64_SIZE" "$$ARM64_SHA" > agent-manifest.json && \
		sha256sum apis-agent-linux-amd64 apis-agent-linux-arm64 agent-manifest.json > SHA256SUMS && \
		sha256sum -c SHA256SUMS

# Full repository acceptance verification
verify-all: security-regression test build-server build-agent
