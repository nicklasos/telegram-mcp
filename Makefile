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

.PHONY: help
help:
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'
