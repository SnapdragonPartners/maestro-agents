.PHONY: build test test-mcptools test-integration test-coverage lint vuln tidy sqlc deps check-deps install-lint install-govulncheck install-sqlc install-hooks clean

# Tool versions. Keep in sync by hand with .github/workflows/ci.yml (and
# scheduled-security.yml for govulncheck); GitHub Actions cannot read them
# from here.
GOLANGCI_VERSION ?= v1.64.8
GOVULNCHECK_VERSION ?= v1.1.4
SQLC_VERSION ?= v1.31.1

# Nested modules built, linted and tested beside the root. mcptools/ (ADR
# 0025, item 8) is its own module, tagged mcptools/vX.Y.Z, so the MCP SDK
# stays out of the root module's graph. Each requires a released root with
# no replace directive; CI also tests it against the root at HEAD through a
# temporary go.work.
NESTED_MODULES := mcptools

# Compile every package, then build each agent under cmd/<agent>/ into
# bin/<agent>. With no cmd/ directory, only the compile step runs.
build:
	go build ./...
	@for dir in $(NESTED_MODULES); do echo "==> $$dir"; (cd "$$dir" && go build ./...) || exit 1; done
	@for dir in cmd/*/; do \
		[ -d "$$dir" ] || continue; \
		name=$$(basename "$$dir"); \
		echo "==> bin/$$name"; \
		go build -o "bin/$$name" "./$$dir" || exit 1; \
	done

# Unit tests with the race detector and coverage. No network, no keys.
# The Postgres store's tests (store/pgstore) also run when
# MAESTRO_AGENTS_POSTGRES_DSN names a server, and skip otherwise.
# Single test: make test TESTARGS='-run TestName ./...'
# TESTARGS applies to the root module only, and when it is set the nested
# modules are skipped; use `make test-mcptools TESTARGS=...` for mcptools.
test:
	go test -race -cover $(TESTARGS) ./...
ifeq ($(strip $(TESTARGS)),)
	@for dir in $(NESTED_MODULES); do echo "==> $$dir"; (cd "$$dir" && go test -race -cover ./...) || exit 1; done
endif

# The mcptools module's unit tests (ADR 0025, item 8).
test-mcptools:
	cd mcptools && go test -race -cover $(TESTARGS) ./...

# Integration tests live behind the `integration` build tag and may need
# network access or provider keys; each test skips when its prerequisites
# are absent. Run them locally before review; do not punt them to CI.
test-integration:
	go test -race -tags=integration -count=1 $(TESTARGS) ./...
ifeq ($(strip $(TESTARGS)),)
	@for dir in $(NESTED_MODULES); do echo "==> $$dir"; (cd "$$dir" && go test -race -tags=integration -count=1 ./...) || exit 1; done
endif

# HTML coverage report in coverage/.
test-coverage:
	@mkdir -p coverage
	go test -coverprofile=coverage/coverage.out ./...
	go tool cover -html=coverage/coverage.out -o coverage/coverage.html
	@echo "Coverage report: coverage/coverage.html"

# go vet plus golangci-lint (which also checks gofmt/goimports/gci), and
# sqlc diff: the Postgres store's generated queries match their SQL.
# Read-only: it reports problems and never rewrites files.
lint: install-lint install-sqlc
	go vet ./...
	golangci-lint run
	cd store/pgstore && sqlc diff
	@for dir in $(NESTED_MODULES); do echo "==> $$dir"; (cd "$$dir" && go vet ./... && golangci-lint run) || exit 1; done

# Known-vulnerability scan of the module's dependencies.
vuln: install-govulncheck
	govulncheck ./...
	@for dir in $(NESTED_MODULES); do echo "==> $$dir"; (cd "$$dir" && govulncheck ./...) || exit 1; done

# Regenerate the Postgres store's queries (store/pgstore/internal/pgdb)
# from its migrations and queries/*.sql (ADR 0027).
sqlc: install-sqlc
	cd store/pgstore && sqlc generate

tidy:
	go mod tidy
	@for dir in $(NESTED_MODULES); do echo "==> $$dir"; (cd "$$dir" && go mod tidy) || exit 1; done

# Check for, and install where possible, the tools the targets above need.
deps: check-deps install-lint install-govulncheck install-sqlc install-hooks

check-deps:
	@command -v go > /dev/null || { echo "go is required: https://go.dev/dl/"; exit 1; }
	@echo "go: $$(go version)"

install-lint:
	@command -v golangci-lint > /dev/null || { \
		echo "Installing golangci-lint $(GOLANGCI_VERSION)..."; \
		go install github.com/golangci/golangci-lint/cmd/golangci-lint@$(GOLANGCI_VERSION); \
	}

install-govulncheck:
	@command -v govulncheck > /dev/null || { \
		echo "Installing govulncheck $(GOVULNCHECK_VERSION)..."; \
		go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION); \
	}

install-sqlc:
	@command -v sqlc > /dev/null || { \
		echo "Installing sqlc $(SQLC_VERSION)..."; \
		go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION); \
	}

# Install git hooks (non-fatal on read-only checkouts / CI).
install-hooks:
	@if [ -d .git ] && [ -w .git/hooks ]; then \
		cp hooks/pre-push .git/hooks/pre-push && chmod +x .git/hooks/pre-push; \
		echo "Git hooks installed"; \
	fi

clean:
	rm -rf bin/ coverage/
