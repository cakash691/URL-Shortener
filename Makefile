# Run `make` to list the commands.

# Load .env if it exists and pass its variables to every command.
-include .env
export

.DEFAULT_GOAL := help

## up: start Postgres and Redis in Docker and wait until they're ready
.PHONY: up
up:
	docker compose up -d --wait

## down: stop Postgres and Redis (Postgres data is kept)
.PHONY: down
down:
	docker compose down

## db-reset: delete all data and start fresh
.PHONY: db-reset
db-reset:
	docker compose down -v
	docker compose up -d --wait

## psql: open a SQL shell on the database
.PHONY: psql
psql:
	docker compose exec postgres psql -U shortener -d shortener

## redis-cli: open a Redis shell (try KEYS * or MONITOR)
.PHONY: redis-cli
redis-cli:
	docker compose exec redis redis-cli

## run: start Postgres and Redis if needed, then run the server on :8080
.PHONY: run
run: up
	go run ./cmd/server

## build: compile the server to bin/server
.PHONY: build
build:
	go build -o bin/server ./cmd/server

## test: run all tests, including integration tests against Postgres and Redis
.PHONY: test
test: up
	go test ./...

## test-unit: run only the tests that need neither Postgres nor Redis
.PHONY: test-unit
test-unit:
	go test -short ./...

## cover: run all tests and show coverage per function
.PHONY: cover
cover: up
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

## check: verify formatting and run go vet (do this before committing)
.PHONY: check
check:
	@test -z "$$(gofmt -l .)" || (echo "These files need gofmt (run make fmt):"; gofmt -l .; exit 1)
	go vet ./...

## fmt: format all Go code
.PHONY: fmt
fmt:
	gofmt -w .

## rename: set your module path, e.g. make rename MODULE=github.com/<you>/url-shortener
.PHONY: rename
rename:
	@test -n "$(MODULE)" || (echo "usage: make rename MODULE=github.com/<your-username>/url-shortener"; exit 1)
	@old=$$(go list -m); \
	go mod edit -module $(MODULE); \
	grep -rl --include='*.go' "$$old" . | xargs sed -i.bak "s#$$old#$(MODULE)#g"; \
	find . -name '*.go.bak' -delete; \
	echo "module renamed: $$old -> $(MODULE)"
	go build ./...

## help: list commands
.PHONY: help
help:
	@awk '/^## /{sub(/^## /,""); i=index($$0,": "); printf "  %-10s %s\n", substr($$0,1,i-1), substr($$0,i+2)}' $(MAKEFILE_LIST)
