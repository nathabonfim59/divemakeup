GO ?= $(shell if [ -x "$$HOME/.local/go1.27.5/bin/go" ]; then echo "$$HOME/.local/go1.27.5/bin/go"; else command -v go 2>/dev/null || echo go; fi)
VERSION ?= 0.2.0

.PHONY: gates test race vet fuzz bench visual-offline build-all icons package-macos package-windows package-linux package-thin package-bundled tidy fmt

tidy:
	GOTOOLCHAIN=local $(GO) mod tidy

fmt:
	"$$(GOTOOLCHAIN=local "$(GO)" env GOROOT)/bin/gofmt" -w .

gates:
	GO_BIN="$(GO)" ./scripts/check_gates.sh

test:
	GOTOOLCHAIN=local CGO_ENABLED=0 $(GO) test -v -count=1 ./...

race:
	GOTOOLCHAIN=local CGO_ENABLED=1 $(GO) test -race -count=1 ./...

vet:
	GOTOOLCHAIN=local $(GO) vet ./...

FUZZ_TIME ?= 5s
fuzz:
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzStreamingCommandParser -fuzztime=$(FUZZ_TIME) ./internal/dsl
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzProtocolAndAuth -fuzztime=$(FUZZ_TIME) ./internal/ipc
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzCoordinateRotationAndRect -fuzztime=$(FUZZ_TIME) ./internal/domain
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzSensitiveClassifierAndSelfPollution -fuzztime=$(FUZZ_TIME) ./internal/privacy
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzQwenServerEventDecode -fuzztime=$(FUZZ_TIME) ./internal/adapters/realtime/qwen
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzGeminiBidiDecode -fuzztime=$(FUZZ_TIME) ./internal/adapters/realtime/gemini
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -fuzz=FuzzVFSPathAndPatch -fuzztime=$(FUZZ_TIME) ./internal/store

bench:
	GOTOOLCHAIN=local TMPDIR=/tmp $(GO) test -run=^$$ -bench=. -benchmem -benchtime=200ms ./internal/dsl ./internal/ipc ./internal/domain ./internal/privacy

visual-offline:
	./scripts/run_full_visual_tests.sh --mode offline

icons:
	GOTOOLCHAIN=local $(GO) run ./scripts/gen_icons.go

build-all:
	rm -rf bin/darwin-arm64 bin/darwin-amd64 bin/windows-amd64 bin/windows-arm64
	mkdir -p bin/darwin-arm64 bin/darwin-amd64 bin/windows-amd64 bin/windows-arm64
	GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -o bin/darwin-arm64/ ./cmd/...
	GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -o bin/darwin-amd64/ ./cmd/...
	GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -ldflags="-H=windowsgui" -o bin/windows-amd64/ ./cmd/dive ./cmd/dive-approval ./cmd/dive-launcher
	GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -o bin/windows-amd64/ ./cmd/dive-broker ./cmd/dive-supervisor ./cmd/dive-runtime ./cmd/dive-mcp ./cmd/dive-claude-bridge
	GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GO) build -ldflags="-H=windowsgui" -o bin/windows-arm64/ ./cmd/dive ./cmd/dive-approval ./cmd/dive-launcher
	GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GO) build -o bin/windows-arm64/ ./cmd/dive-broker ./cmd/dive-supervisor ./cmd/dive-runtime ./cmd/dive-mcp ./cmd/dive-claude-bridge

package-macos:
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE="$(or $(BUNDLE_MODE),thin)" ARCH=arm64 ./scripts/package_macos.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE="$(or $(BUNDLE_MODE),thin)" ARCH=amd64 ./scripts/package_macos.sh

package-windows:
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE="$(or $(BUNDLE_MODE),thin)" ARCH=amd64 ./scripts/package_windows.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE="$(or $(BUNDLE_MODE),thin)" ARCH=arm64 ./scripts/package_windows.sh

package-linux:
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE="$(or $(BUNDLE_MODE),thin)" ARCH=amd64 ./scripts/package_linux.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE="$(or $(BUNDLE_MODE),thin)" ARCH=arm64 ./scripts/package_linux.sh

package-thin:
	$(MAKE) VERSION="$(VERSION)" BUNDLE_MODE=thin package-macos package-windows package-linux

package-bundled:
	@root="$${LOCAL_LLM_ROOT:-dist}"; \
	for target in darwin-arm64 windows-amd64 windows-arm64 linux-amd64 linux-arm64; do \
	  dir="$${root}/local-llm-$${target}"; \
	  test -d "$$dir" || { echo "Missing per-target staging dir $$dir (run OS=$${target%-*} ARCH=$${target#*-} OUT_DIR=$$dir ./scripts/fetch_local_llm_bundle.sh)"; exit 1; }; \
	done
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE=bundled LOCAL_LLM_DIR="$${LOCAL_LLM_ROOT:-dist}/local-llm-darwin-arm64" ARCH=arm64 ./scripts/package_macos.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE=bundled LOCAL_LLM_DIR="$${LOCAL_LLM_ROOT:-dist}/local-llm-windows-amd64" ARCH=amd64 ./scripts/package_windows.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE=bundled LOCAL_LLM_DIR="$${LOCAL_LLM_ROOT:-dist}/local-llm-windows-arm64" ARCH=arm64 ./scripts/package_windows.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE=bundled LOCAL_LLM_DIR="$${LOCAL_LLM_ROOT:-dist}/local-llm-linux-amd64" ARCH=amd64 ./scripts/package_linux.sh
	GO_BIN="$(GO)" VERSION="$(VERSION)" BUNDLE_MODE=bundled LOCAL_LLM_DIR="$${LOCAL_LLM_ROOT:-dist}/local-llm-linux-arm64" ARCH=arm64 ./scripts/package_linux.sh
