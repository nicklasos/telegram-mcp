# Load .env if it exists
ifneq (,$(wildcard .env))
    include .env
    export
endif

APP := telegram-mcp
BIN := bin/$(APP)

.PHONY: run
run: ## Run the web server locally
	go run ./cmd/telegram-mcp serve

.PHONY: user
user: ## Create a user: make user NAME=nick (add ADMIN=--admin for an admin)
	go run ./cmd/telegram-mcp user create $(NAME) $(ADMIN)

.PHONY: build
build: ## Build the binary into bin/
	CGO_ENABLED=0 go build -o $(BIN) ./cmd/telegram-mcp

.PHONY: test
test: ## Run all tests
	go test ./...

.PHONY: test-race
test-race:
	go test -race ./...

.PHONY: lint
lint: ## Run golangci-lint
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run ./...

.PHONY: fmt
fmt:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 fmt ./...

.PHONY: sqlc
sqlc: ## Regenerate internal/db from migrations and queries
	sqlc generate

.PHONY: tidy
tidy:
	go mod tidy

.PHONY: key
key: ## Print a new ENCRYPTION_KEY
	@openssl rand -base64 32

# ---------------------------------------------------------------- deploy
# Servers: deploy/inventory/hosts.yml, secrets: deploy/group_vars/all/secrets.yml
# (both ignored by git; copy the examples). Or name the server on the command
# line: make deploy-remote DEPLOY_HOST=203.0.113.10 DEPLOY_DOMAIN=tg.example.com
# (not HOST: .env sets that for the app).
DEPLOY_USER ?= root
DEPLOY_PORT ?= 7081
DEPLOY_TLS ?= cloudflare
comma := ,
DEPLOY_ARGS = $(if $(DEPLOY_HOST),-i "$(DEPLOY_HOST)$(comma)" -e ansible_user=$(DEPLOY_USER) -e domain=$(DEPLOY_DOMAIN) -e app_port=$(DEPLOY_PORT) -e tls_mode=$(DEPLOY_TLS))

.PHONY: deploy-remote
deploy-remote: ## Install or update the server with Ansible, from your machine
	cd deploy && ansible-playbook deploy.yml $(DEPLOY_ARGS) $(ARGS)

.PHONY: deploy-check
deploy-check: ## Check the playbook and list the servers it deploys to
	cd deploy && ansible-playbook deploy.yml --syntax-check $(DEPLOY_ARGS) && ansible-inventory --graph $(DEPLOY_ARGS)

.PHONY: deploy
deploy: ## Run on the server: pull, build, restart
	git pull --ff-only
	PATH="$$PATH:/usr/local/go/bin" GOTOOLCHAIN=auto GOFLAGS=-buildvcs=false $(MAKE) build
	$$( [ "$$(id -u)" = 0 ] || echo sudo ) supervisorctl restart $(APP)

# ---------------------------------------------------------------- docker
.PHONY: docker-up
docker-up: ## Build and start with Docker Compose
	docker compose up -d --build

.PHONY: docker-logs
docker-logs:
	docker compose logs -f

.PHONY: help
help:
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'
