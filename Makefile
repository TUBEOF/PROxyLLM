BINARY := proxyllm

# Go packages scoped to the module's own code — `./...` would descend into
# webui/node_modules (some npm packages ship Go sources) and break
# vet/test/lint runs. The explicit list is also what CI uses.
GO_PKGS := ./cmd/... ./internal/... ./webui

.PHONY: build test test-race test-backup lint lint-tool fmt vet run clean docker webui-install webui-build webui-lint webui-typecheck webui-test webui-assets check-tests

# The golangci-lint version CI pins (ci.yml, golangci-lint-action). Bumped
# together with that pin or not at all: a linter newer or older than the gate
# reports findings CI does not have, which is worse than no local lint at all —
# this repo has already been bitten by a locally-installed 2.6.2 that refused to
# load the module entirely.
GOLANGCI_VERSION := v2.15.0

build:
	go build -trimpath -o $(BINARY) ./cmd/proxyllm

test:
	go test $(GO_PKGS)

test-race:
	go test -race $(GO_PKGS)

# Backup/restore round trip against the live PostgreSQL DATABASE_URL names.
# psql, pg_dump and pg_restore must be the server's major version; the role
# needs CREATEDB. No Docker; the CI "installer" job runs it too.
test-backup:
	bash scripts/test-backup.sh

# Conformance matrix against a MockServer started by testcontainers (needs
# Docker; MOCKSERVER_URL/JAR are not consulted). The disposable PostgreSQL and
# Redis come from the compose `test` profile on ports that do not collide with
# a development instance. ADR-027d.
TEST_COMPOSE := docker compose -p proxyllm-test -f docker/compose.yaml --profile test
TEST_DATABASE_URL := postgres://proxyllm:proxyllm@127.0.0.1:55432/proxyllm?sslmode=disable
TEST_REDIS_URL := redis://127.0.0.1:56379/0

test-e2e-container:
	$(TEST_COMPOSE) up -d --wait postgres-test redis-test
	@trap '$(TEST_COMPOSE) down -v --remove-orphans' EXIT; \
		DATABASE_URL='$(TEST_DATABASE_URL)' REDIS_URL='$(TEST_REDIS_URL)' \
		MOCKSERVER_CONTAINER=1 go test -race ./internal/e2e -run 'TestMatrix' -count=1

# Installs the pinned linter into $(go env GOPATH)/bin. Needed once per machine
# (and after every GOLANGCI_VERSION bump); `make lint` then works.
lint-tool:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	@echo "golangci-lint $(GOLANGCI_VERSION) installed in $(shell go env GOPATH)/bin"

lint:
	golangci-lint run $(GO_PKGS)

fmt:
	go fmt $(GO_PKGS)

vet:
	go vet $(GO_PKGS)

# Guards the suite against erosion: a deleted test, a weakened one, a new skip
# or a tautology fails; assertions that re-encode a production condition are
# reported without failing.
check-tests:
	go run ./cmd/checktests

run: build
	./$(BINARY)

clean:
	rm -f $(BINARY) $(BINARY).exe

# Development: build the image from source and run the deployment compose
# file against it (IMAGE overrides the pinned registry image). `--pull
# missing` keeps the stack's pull_policy from trying to fetch the local
# proxyllm:dev tag from a registry.
docker:
	docker build -f docker/Dockerfile -t proxyllm:dev .
	IMAGE=proxyllm:dev docker compose -f docker/compose.yaml up --pull missing

# --- WebUI (dist is embedded via webui/embed.go) ----------------------

webui-install:
	cd webui && npm ci

# Builds the SPA into webui/dist (replacing the committed placeholder
# index.html), so a subsequent `make build` embeds the real assets.
webui-build:
	cd webui && npm run build

webui-lint:
	cd webui && npm run lint

webui-typecheck:
	cd webui && npm run typecheck

webui-test:
	cd webui && npm test

# Full asset pipeline: install (when node_modules is absent), build, then
# embed via the normal Go build.
webui-assets: webui-install webui-build
	@echo "WebUI assets built into webui/dist — run 'make build' to embed them into the binary."
