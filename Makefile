GREEN = \033[0;32m
BLUE = \033[0;34m
RED = \033[0;31m
NC = \033[0m

include version.mk

all: build

prepare:
	@echo -e ":: $(GREEN)Preparing environment...$(NC)"
	@echo -e "  -> Downloading go dependencies..."
	@go mod download \
		&& echo -e "==> $(BLUE)Successfully downloaded go dependencies$(NC)" \
		|| (echo -e "==> $(RED)Failed to download go dependencies$(NC)" && exit 1)

build:
	@echo -e ":: $(GREEN)Building all binaries...$(NC)"
	@$(MAKE) -C cmd/cara-server build
	@$(MAKE) -C cmd/cara-agent build
	@$(MAKE) -C cmd/caractl build
	@echo -e "==> $(BLUE)All binaries built successfully$(NC)"

# package builds the release packages for one architecture into dist/ with
# scripts/release/package.sh, the script the release workflow and test/vm use.
#   make package               the host's architecture
#   make package ARCH=amd64
ARCH ?= $(shell go env GOARCH)

package:
	@echo -e ":: $(GREEN)Packaging cara $(CARA_VERSION) for linux/$(ARCH)...$(NC)"
	@scripts/release/package.sh $(ARCH) dist \
		&& echo -e "==> $(BLUE)Packages are in dist/$(NC)" \
		|| (echo -e "==> $(RED)Packaging failed$(NC)" && exit 1)

run-server:
	@$(MAKE) -C cmd/cara-server run

run-agent:
	@$(MAKE) -C cmd/cara-agent run

run-cli:
	@$(MAKE) -C cmd/caractl run

# install-cli installs a `cara` wrapper for caractl into a PATH directory, so the
# everyday command is `cara get nodes` instead of
# `./bin/caractl --server http://... get nodes`.
#
# A wrapper in PATH is used rather than a shell alias so it needs no `source`:
# `source` inside a make recipe runs in a child shell and cannot change the
# interactive one. A new terminal picks the command up for free; the current
# shell needs at most a `rehash` (zsh) / `hash -r` (bash).
#
# The wrapper bakes the control-plane address in as the default, still lets a
# caller override it by exporting CARA_SERVER, and the --server flag overrides
# both. Per machine:
#   make install-cli                                     # localhost (server box)
#   make install-cli CARA_SERVER=http://10.1.253.7:8080  # remote (agent box)
#
# CLI_BINDIR must be on PATH; ~/.local/bin is the default because it usually is
# and is writable without sudo.
CARA_SERVER ?= http://127.0.0.1:8080
CARACTL_BIN := $(abspath bin/caractl)
CLI_BINDIR ?= $(HOME)/.local/bin
CLI_LINK := $(CLI_BINDIR)/cara

install-cli: build
	@echo -e ":: $(GREEN)Installing cara shortcut...$(NC)"
	@mkdir -p "$(CLI_BINDIR)"
	@printf '%s\n' \
	  '#!/bin/sh' \
	  '# cara — managed by make install-cli; edit via that target, not by hand' \
	  'export CARA_SERVER="$${CARA_SERVER:-$(CARA_SERVER)}"' \
	  'exec "$(CARACTL_BIN)" "$$@"' \
	  > "$(CLI_LINK)"
	@chmod +x "$(CLI_LINK)"
	@echo -e "==> $(BLUE)wrote $(CLI_LINK) (default server $(CARA_SERVER))$(NC)"
	@case ":$$PATH:" in \
	  *":$(CLI_BINDIR):"*) echo -e "  -> run $(GREEN)cara get nodes$(NC) (new terminal, or 'rehash' in this one)" ;; \
	  *) echo -e "  -> $(RED)WARNING:$(NC) $(CLI_BINDIR) is not on PATH; add it or set CLI_BINDIR=<a dir on PATH>" ;; \
	esac

uninstall-cli:
	@rm -f "$(CLI_LINK)" && echo -e "==> $(BLUE)removed $(CLI_LINK)$(NC)"

test:
	@echo -e ":: $(GREEN)Running tests...$(NC)"
	@go test -cover ./... \
		&& echo -e "==> $(BLUE)All tests passed$(NC)" \
		|| (echo -e "==> $(RED)Tests failed$(NC)" && exit 1)

# The version is pinned here so that CI and every developer run the same one.
.PHONY: lint
lint:
	@echo -e ":: $(GREEN)Running linters...$(NC)"
	@go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run \
		&& echo -e "==> $(BLUE)No lint issues$(NC)" \
		|| (echo -e "==> $(RED)Lint failed$(NC)" && exit 1)

# The store, adapter and cmd packages carry e2e tests next to their code, such as
# a hook between a read and its compare-and-swap. They run as separate go tests
# because -args -verbose is defined only by the test/integration suite.
test-integration:
	@echo -e ":: $(GREEN)Running integration tests (requires Docker)...$(NC)"
	@go test -v -tags e2e -timeout 180s ./test/integration/... $(if $(VERBOSE),-args -verbose) \
		&& go test -v -tags e2e -timeout 120s ./internal/store/postgres/... \
		&& go test -v -tags e2e -timeout 120s ./internal/server/adapter/... ./cmd/... \
		&& echo -e "==> $(BLUE)All integration tests passed$(NC)" \
		|| (echo -e "==> $(RED)Integration tests failed$(NC)" && exit 1)

# E2E_OVERLAY=1 also runs a disposable Headscale and reaches the agent over it.
test-agent-access-e2e:
	@echo -e ":: $(GREEN)Running isolated agent-access rehearsal (about 2 minutes)...$(NC)"
	@./scripts/e2e/agent-access.sh \
		&& echo -e "==> $(BLUE)Agent-access rehearsal passed$(NC)" \
		|| (echo -e "==> $(RED)Agent-access rehearsal failed$(NC)" && exit 1)

test-orphan-e2e:
	@echo -e ":: $(GREEN)Running isolated orphan-cleanup rehearsal (about 4 minutes)...$(NC)"
	@./scripts/e2e/orphan-cleanup.sh \
		&& echo -e "==> $(BLUE)Orphan-cleanup rehearsal passed$(NC)" \
		|| (echo -e "==> $(RED)Orphan-cleanup rehearsal failed$(NC)" && exit 1)

test-managed-failover-e2e:
	@echo -e ":: $(GREEN)Running isolated Managed-volume failover rehearsal (about 10 minutes)...$(NC)"
	@./scripts/e2e/managed-failover.sh \
		&& echo -e "==> $(BLUE)Managed-volume failover rehearsal passed$(NC)" \
		|| (echo -e "==> $(RED)Managed-volume failover rehearsal failed$(NC)" && exit 1)

test-recovery-e2e:
	@echo -e ":: $(GREEN)Running isolated local-recovery rehearsal (about 9 minutes)...$(NC)"
	@./scripts/e2e/local-recovery.sh \
		&& echo -e "==> $(BLUE)Local-recovery rehearsal passed$(NC)" \
		|| (echo -e "==> $(RED)Local-recovery rehearsal failed$(NC)" && exit 1)

# PGDIFF_IMAGE=<reference> runs it against a copy of cara-postgres published
# somewhere other than GHCR; E2E_INSECURE_REGISTRY=<host:port> lets the
# isolated daemon pull that copy from a plain-HTTP registry.
test-pgdiff-e2e:
	@echo -e ":: $(GREEN)Running isolated PostgresDifferential rehearsal (about 5 minutes)...$(NC)"
	@./scripts/e2e/postgres-differential.sh \
		&& echo -e "==> $(BLUE)PostgresDifferential rehearsal passed$(NC)" \
		|| (echo -e "==> $(RED)PostgresDifferential rehearsal failed$(NC)" && exit 1)

schemas:
	@echo -e ":: $(GREEN)Generating JSON Schemas...$(NC)"
	@go run ./cmd/schemagen \
		&& echo -e "==> $(BLUE)Schemas generated successfully$(NC)" \
		|| (echo -e "==> $(RED)Schema generation failed$(NC)" && exit 1)

# The dev stack reads MinIO's credentials from .env, which is gitignored so the
# compose file carries no credentials at all. Making it a file target means make
# creates it on first use and never mentions it again — the alternative is every
# clone failing on a password that is not a secret, which teaches people that
# credential handling is noise.
.env:
	@cp .env.example .env
	@echo -e "  -> $(BLUE)created .env from .env.example$(NC)"

dev-up: .env
	@echo -e ":: $(GREEN)Starting development services (PostgreSQL + Headscale)...$(NC)"
	@docker compose up -d --wait \
		&& echo -e "==> $(BLUE)Development services are ready$(NC)" \
		|| (echo -e "==> $(RED)Failed to start development services$(NC)" && exit 1)

dev-down:
	@echo -e ":: $(GREEN)Stopping development services...$(NC)"
	@docker compose down \
		&& echo -e "==> $(BLUE)Services stopped$(NC)"

dev-reset: .env
	@echo -e ":: $(GREEN)Resetting development environment (wiping data)...$(NC)"
	@docker compose down -v \
		&& docker compose up -d --wait \
		&& echo -e "==> $(BLUE)Development environment reset complete$(NC)" \
		|| (echo -e "==> $(RED)Failed to reset development environment$(NC)" && exit 1)

# The dev server's break-glass token lives in .dev-break-glass-token, created on
# first use. Export it as CARA_TOKEN to use caractl against the dev server.
dev-server: dev-up build
	@[ -s .dev-break-glass-token ] || (umask 077 && openssl rand -base64 32 > .dev-break-glass-token)
	@echo -e ":: $(GREEN)Starting cara-server (CARA_TOKEN is in .dev-break-glass-token)...$(NC)"
	@BREAK_GLASS_TOKEN_FILE=.dev-break-glass-token ./bin/cara-server

dev-logs:
	@docker compose logs -f

# All three depend on .env for the same reason dev-up does: every docker compose
# call below resolves MinIO's credentials through it, and the compose file uses
# the ':?' form, so a clone that has never run dev-up fails inside Compose rather
# than at a step that could have created the file. It only guarantees the file
# exists — a .env that predates a new required variable is still the operator's
# to reconcile, and the ':?' message names the variable when that happens.
walg-backup: .env
	@echo -e ":: $(GREEN)Taking a control-plane base backup...$(NC)"
	@./scripts/walg-backup.sh \
		&& echo -e "==> $(BLUE)Backup complete$(NC)" \
		|| (echo -e "==> $(RED)Backup failed$(NC)" && exit 1)

walg-restore: .env
	@echo -e ":: $(GREEN)Restoring the control-plane database...$(NC)"
	@./scripts/walg-restore.sh $(if $(MODE),$(MODE),verify) $(ARGS) \
		&& echo -e "==> $(BLUE)Restore complete$(NC)" \
		|| (echo -e "==> $(RED)Restore failed$(NC)" && exit 1)

walg-verify: .env
	@echo -e ":: $(GREEN)Verifying the control-plane backups...$(NC)"
	@./scripts/walg-verify.sh $(ARGS) \
		&& echo -e "==> $(BLUE)Verification complete$(NC)" \
		|| (echo -e "==> $(RED)Verification failed$(NC)" && exit 1)

# The image for PostgresDifferential databases and the Node's pgBackRest repo
# host. Built for the host architecture under the name manifests use, which is
# also what the workflow publishes; the image ID and recorded versions are
# printed so two builds can be compared.
CARA_POSTGRES_IMAGE ?= ghcr.io/nycu-sdc/cara-postgres:16

build-cara-postgres-image:
	@echo -e ":: $(GREEN)Building $(CARA_POSTGRES_IMAGE)...$(NC)"
	@docker build -t $(CARA_POSTGRES_IMAGE) deploy/images/cara-postgres/16 \
		&& docker image inspect $(CARA_POSTGRES_IMAGE) --format '  -> image ID {{.Id}}' \
		&& docker run --rm --entrypoint cat $(CARA_POSTGRES_IMAGE) /usr/share/cara/image-versions | sed 's/^/  -> /' \
		&& echo -e "==> $(BLUE)Image built$(NC)" \
		|| (echo -e "==> $(RED)Image build failed$(NC)" && exit 1)

test-cara-postgres-image: build-cara-postgres-image
	@echo -e ":: $(GREEN)Running the cara-postgres image smoke test (about 2 minutes)...$(NC)"
	@CARA_POSTGRES_IMAGE=$(CARA_POSTGRES_IMAGE) ./scripts/image/cara-postgres-smoke.sh \
		&& echo -e "==> $(BLUE)Image smoke test passed$(NC)" \
		|| (echo -e "==> $(RED)Image smoke test failed$(NC)" && exit 1)

install-hooks:
	@echo -e ":: $(GREEN)Installing git hooks...$(NC)"
	@git config core.hooksPath .githooks \
		&& echo -e "==> $(BLUE)Git hooks installed (using .githooks/)$(NC)" \
		|| (echo -e "==> $(RED)Failed to configure git hooks$(NC)" && exit 1)

.PHONY: all prepare build package run-server run-agent run-cli test test-integration test-agent-access-e2e test-orphan-e2e test-recovery-e2e test-managed-failover-e2e test-pgdiff-e2e schemas
.PHONY: dev-up dev-down dev-reset dev-server dev-logs install-hooks
.PHONY: walg-backup walg-restore walg-verify
.PHONY: build-cara-postgres-image test-cara-postgres-image
