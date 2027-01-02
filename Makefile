.PHONY: up down dev api web worker build test test-integration lint tidy fmt migrate migrate-down migrate-status sqlc seed admin-grant swagger

## Start Postgres + Redis in the background
up:
	docker compose up -d db redis

## Stop and remove all compose services
down:
	docker compose down

## Run backend and frontend together.
## No process manager is used in Phase 0 — open separate terminals instead:
##   make api
##   make web
##   make worker
dev:
	@echo "Run these in separate terminals:"
	@echo "  make api    # Go API on :3000"
	@echo "  make web    # Next.js dev server"
	@echo "  make worker # background jobs"

## Run the Go API (requires `make up` first and a .env file)
api:
	cd apps/backend && go run ./cmd/api

## Run the background worker (requires `make up` first and a .env file)
worker:
	cd apps/backend && go run ./cmd/worker

## Apply all pending database migrations
migrate:
	cd apps/backend && go run ./cmd/migrate up

## Roll back the most recent migration
migrate-down:
	cd apps/backend && go run ./cmd/migrate down

## Show migration status
migrate-status:
	cd apps/backend && go run ./cmd/migrate status

## Seed default plans (free / pro / enterprise) — idempotent
seed:
	cd apps/backend && go run ./cmd/seed

## Grant (or revoke) a platform role for an existing user, e.g.
##   make admin-grant EMAIL=user@example.com ROLE=superadmin
##   make admin-grant EMAIL=user@example.com ROLE=none   # revoke
## Promote-only: never creates a user or sets a password.
admin-grant:
	cd apps/backend && go run ./cmd/grantadmin -email "$(EMAIL)" -role "$(ROLE)"

## Run the Next.js dev server
web:
	cd apps/frontend && pnpm dev

## Build backend binaries and frontend production build
build:
	cd apps/backend && go build -o bin/api ./cmd/api && go build -o bin/worker ./cmd/worker
	cd apps/frontend && pnpm build

## Run backend tests (integration tests skip unless DATABASE_URL/REDIS_URL are set)
test:
	cd apps/backend && go test ./...

## Run all backend tests against throwaway Postgres + Redis containers, e.g.
##   make test-integration ARGS="-run TestBilling"
test-integration:
	@./scripts/test-integration.sh $(ARGS)

## Lint the backend (golangci-lint if installed, else go vet)
## Uses go.mod's Go version: golangci-lint cannot read a newer toolchain's export data.
lint:
	@cd apps/backend && if command -v golangci-lint >/dev/null 2>&1; then \
		GOTOOLCHAIN=go$$(awk '/^go /{print $$2}' go.mod) golangci-lint run; \
	else \
		echo "golangci-lint not found, falling back to go vet (CI runs golangci-lint v2.12.2)"; \
		go vet ./...; \
	fi

## Tidy go.mod/go.sum
tidy:
	cd apps/backend && go mod tidy

## Format Go source
fmt:
	cd apps/backend && go fmt ./...

## Regenerate sqlc query code (requires sqlc installed: go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest)
sqlc:
	cd apps/backend && sqlc generate

## Regenerate Swagger/OpenAPI docs (requires swag installed: go install github.com/swaggo/swag/cmd/swag@latest)
## Deliberately WITHOUT --useStructName: that flag names each definition by its
## bare Go struct name, so every module's CreateRequest/SuccessResponse collapsed
## into one definition and whichever package swag parsed last silently won —
## /swagger showed organization.CreateRequest as the body of POST /mcp-keys and
## POST /connectors. Package-qualified names are uglier but cannot collide as
## modules are added. Do not re-add the flag.
swagger:
	cd apps/backend && swag init -g cmd/api/main.go -o docs --parseDependency --parseInternal
