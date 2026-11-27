TEST_DB_NAME  ?= gitpit-test-pg
TEST_DB_PORT  ?= 54329
TEST_DB_URL   ?= postgres://gitpit:test@127.0.0.1:$(TEST_DB_PORT)/gitpit?sslmode=disable

.PHONY: ui-dev ui-seed ui-test build test test-db-up test-db-down dev image image-vm image-runner vet

build:
	go build -o bin/gitpit ./cmd/gitpit

vet:
	go vet ./...

# Starts a throwaway Postgres for tests (idempotent), runs tests, leaves DB running.
test: test-db-up
	GITPIT_TEST_DATABASE_URL='$(TEST_DB_URL)' go test -race ./...

test-db-up:
	@docker inspect $(TEST_DB_NAME) >/dev/null 2>&1 || docker run -d --name $(TEST_DB_NAME) \
		-e POSTGRES_USER=gitpit -e POSTGRES_PASSWORD=test -e POSTGRES_DB=gitpit \
		-p 127.0.0.1:$(TEST_DB_PORT):5432 postgres:17-alpine >/dev/null
	@until docker exec $(TEST_DB_NAME) pg_isready -U gitpit -h 127.0.0.1 >/dev/null 2>&1; do sleep 1; done

test-db-down:
	-docker rm -f $(TEST_DB_NAME)

# Dev: compose stack with a dev password.
dev:
	PG_PASSWORD=dev docker compose -f docker/docker-compose.yml up --build

image:
	docker build -f docker/Dockerfile -t gitpit:latest .

image-vm:
	docker build -f docker/Dockerfile --target vm -t gitpit:vm .

image-runner:
	docker build -f docker/Dockerfile --target runner -t gitpit-runner:latest .

# UI dev/test on a throwaway instance (127.0.0.1:13001, DB gitpit_ui, ./.ui-data); needs the test Postgres. See docs/UI.md.
ui-dev: test-db-up
	scripts/ui-dev.sh run

ui-seed:
	scripts/ui-dev.sh seed

ui-test: test-db-up
	scripts/ui-dev.sh test
