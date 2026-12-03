.PHONY: up down logs test test-py test-go test-deps test-all lint e2e e2e-resilience demo

# Throwaway Postgres/Redis for integration tests (separate compose project, non-default ports).
TEST_PG_PORT    ?= 55432
TEST_REDIS_PORT ?= 56379
TEST_ENV_PY = POSTGRES_HOST=localhost POSTGRES_PORT=$(TEST_PG_PORT)
TEST_ENV_GO = TEST_DATABASE_URL="postgres://robo:robo@localhost:$(TEST_PG_PORT)/robo?sslmode=disable" \
              TEST_REDIS_URL="redis://localhost:$(TEST_REDIS_PORT)/0"

up:
	docker compose up --build

down:
	docker compose down -v

logs:
	docker compose logs -f --tail=100

# Unit tests. Postgres/Redis integration tests run when POSTGRES_HOST / TEST_DATABASE_URL /
# TEST_REDIS_URL are set and skip otherwise; `make test-all` starts them for you.
test: test-py test-go

test-py:
	cd funding-service && pytest -q

test-go:
	cd trading-service && go test ./...

test-deps:
	docker compose -p robo-ledger-test -f docker-compose.test.yml up -d --wait

test-all: test-deps
	cd funding-service && $(TEST_ENV_PY) pytest -q
	cd trading-service && $(TEST_ENV_GO) go test -count=1 ./...

lint:
	ruff check . && ruff format --check .
	cd trading-service && go vet ./... && test -z "$$(gofmt -l .)"

# End-to-end tests against a running stack (`make up`, or `docker compose up -d --wait`).
e2e:
	pytest -q tests/e2e -m "not resilience"

# Stops and restarts the trading container mid-flow.
e2e-resilience:
	pytest -q tests/e2e -m resilience

demo:
	./scripts/demo.sh
