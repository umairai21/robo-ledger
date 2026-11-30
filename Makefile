.PHONY: up down test test-py test-go

up:
	docker compose up --build

down:
	docker compose down -v

test: test-py test-go

test-py:
	cd funding-service && pytest -q

test-go:
	cd trading-service && go test ./...
