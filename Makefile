# YCE development commands.
#
# These wrap the tools the repository already relies on so that a contributor
# and an automated check run exactly the same thing.

GO ?= go
GOLANGCI_LINT ?= golangci-lint

# Version stamped into yce-server and yce-agent.
#
# `git describe` covers both cases with one command: on a tagged commit it
# prints the tag, otherwise the abbreviated commit (plus how far past the last
# tag it is, when there is one). Override VERSION where no Git history is
# available — the container builds do exactly that, since the image context
# excludes `.git`.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo development)
GO_LDFLAGS := -X yce/pkg/shared/buildinfo.version=$(VERSION)

# Integration tests are skipped unless a throwaway IvorySQL is pointed at.
# Set it explicitly rather than defaulting to a URL that might be a real
# database.
YCE_TEST_DATABASE_URL ?=

.PHONY: all
all: fmt vet lint test

.PHONY: fmt
fmt:
	$(GO) fmt ./...

.PHONY: fmt-check
fmt-check:
	@unformatted=$$(gofmt -l cmd pkg api); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt required for:"; echo "$$unformatted"; exit 1; \
	fi

.PHONY: vet
vet:
	$(GO) vet ./...

.PHONY: lint
lint:
	@command -v $(GOLANGCI_LINT) >/dev/null 2>&1 || { \
		echo "golangci-lint is not installed; see https://golangci-lint.run"; \
		exit 1; \
	}
	$(GOLANGCI_LINT) run

.PHONY: test
test:
	$(GO) test ./...

.PHONY: test-race
test-race:
	$(GO) test -race ./...

# Runs the database-backed integration tests too. Point
# YCE_TEST_DATABASE_URL at a disposable IvorySQL database: the tests apply
# migrations and write to it.
.PHONY: test-integration
test-integration:
	@if [ -z "$(YCE_TEST_DATABASE_URL)" ]; then \
		echo "set YCE_TEST_DATABASE_URL to a disposable IvorySQL database"; \
		exit 1; \
	fi
	YCE_TEST_DATABASE_URL="$(YCE_TEST_DATABASE_URL)" $(GO) test ./... -count=1

# The metrics catalogue acceptance gate (design §11). Unlike `make test`, this
# is not a fast unit-test target: it starts a disposable VictoriaMetrics, runs
# the real-storage catalogue, GPU collection and declaration-contract tests with
# -count=1, and checks every directory/Namespace subtest from a catalogue
# manifest rather than trusting `go test`'s exit status. CI runs exactly this
# target before release.
.PHONY: test-metrics-catalogue
test-metrics-catalogue:
	./hack/run-metrics-catalogue-gate.sh

# Proves the gate itself blocks incomplete declarations, skipped or missing
# subtests, unreachable storage and a storage container that cannot start, using
# isolated temporary copies and an actual gate startup failure. Slow; run when
# changing the gate.
.PHONY: test-metrics-catalogue-selftest
test-metrics-catalogue-selftest:
	./hack/run-metrics-catalogue-gate.sh --self-test

.PHONY: build
build:
	$(GO) build -ldflags="$(GO_LDFLAGS)" ./...

# Release-shaped binaries, stamped the same way the images are.
.PHONY: build-server
build-server:
	$(GO) build -trimpath -ldflags="-s -w $(GO_LDFLAGS)" -o bin/yce-server ./cmd/yce-server

.PHONY: build-agent
build-agent:
	$(GO) build -trimpath -ldflags="-s -w $(GO_LDFLAGS)" -o bin/yce-agent ./cmd/yce-agent

.PHONY: version
version:
	@echo $(VERSION)

.PHONY: generate-agent-protocol
generate-agent-protocol:
	./hack/generate-agent-protocol.sh

.PHONY: lint-agent-protocol
lint-agent-protocol:
	./hack/run-buf.sh lint

.PHONY: check-agent-protocol
check-agent-protocol: lint-agent-protocol
	./hack/check-agent-protocol.sh

.PHONY: breaking-agent-protocol
breaking-agent-protocol:
	@test -n "$(AGAINST)" || { echo "set AGAINST to a Git reference"; exit 1; }
	./hack/run-buf.sh breaking --against ".git#branch=$(AGAINST)"
