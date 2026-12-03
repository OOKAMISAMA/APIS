.PHONY: security-regression test build-agent lint-install-script redline-audit verify-all

VERSION ?= 1.0.0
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
redline-audit:
	@if git grep -n "regexp" -- internal/server/guard/ internal/guard/; then \
		echo "ERROR: regexp is forbidden in AST guard packages"; exit 1; \
	fi
	@if git grep -n '"crypto/tls"\|"net/http"' -- internal/agent/relay/ ':!internal/agent/relay/*_test.go'; then \
		echo "ERROR: crypto/tls and net/http are forbidden in L4 blind relay production code"; exit 1; \
	fi
	@if git grep -nE 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/; then \
		echo "ERROR: dangerouslySetInnerHTML is forbidden in web/src"; exit 1; \
	fi

# Static CGO_ENABLED=0 cross-compilation for Linux amd64 & arm64 agents
build-agent:
	mkdir -p $(AGENT_OUT_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=$(VERSION)" \
		-o $(AGENT_OUT_DIR)/apis-agent-linux-amd64 ./cmd/agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
		go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=$(VERSION)" \
		-o $(AGENT_OUT_DIR)/apis-agent-linux-arm64 ./cmd/agent
	cd $(AGENT_OUT_DIR) && sha256sum apis-agent-linux-amd64 apis-agent-linux-arm64 > SHA256SUMS && sha256sum -c SHA256SUMS

# Full repository acceptance verification
verify-all: security-regression test build-agent
