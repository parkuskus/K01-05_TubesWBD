.PHONY: generate migrate run worker seed-bench test test-unit test-integration test-scripts setup-test-dbs frontend-install frontend-dev frontend-build frontend-start frontend-check frontend-acceptance observability-up observability-down docker-up docker-down docker-reset docker-logs

generate:
	go run github.com/a-h/templ/cmd/templ@v0.3.960 generate

migrate:
	go run ./cmd/migrate

run:
	go run ./cmd/web

worker:
	go run ./cmd/worker

seed-bench:
	go run ./cmd/seedbench

test:
	go test ./...

test-unit:
	PLATFORM_TEST_DATABASE_URL= TEST_PLATFORM_DATABASE_URL= TARGET_TEST_DATABASE_URL= TARGET_TEST_DATABASE_B_URL= TARGET_DATABASE_URL= BENCHMARK_DATABASE_URL= BENCHMARK_TARGET_DATABASE_URL= TELEMETRY_TEST_DATABASE_URL= MIGRATION_READONLY_TEST_DATABASE_URL= RUN_PERF_BENCHMARK= go test -race -count=1 ./...

test-integration:
	go test -p 1 -race -count=1 -v ./...

test-scripts:
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s scripts -p 'test_*.py'

setup-test-dbs:
	bash ./scripts/setup-test-dbs.sh

frontend-install:
	npm --prefix frontend ci

frontend-dev:
	npm --prefix frontend run dev

frontend-build:
	npm --prefix frontend run build

frontend-start:
	npm --prefix frontend run start

# Requires an explicitly confirmed, seeded disposable F10 runtime; never skips.
frontend-acceptance:
	npm --prefix frontend run test:acceptance

frontend-check:
	npm --prefix frontend run lint
	npm --prefix frontend run format:check
	npm --prefix frontend run typecheck
	npm --prefix frontend test
	npm --prefix frontend run build
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s scripts -p 'test_browser_fixture.py'

# Optional Docker Desktop local stack; requires OBS_GRAFANA_PASSWORD in the
# process environment. Do not let Compose read the application's private .env.
observability-up:
	docker compose --env-file /dev/null -f observability/compose.yaml up -d

observability-down:
	OBS_GRAFANA_PASSWORD=unused docker compose --env-file /dev/null -f observability/compose.yaml down

# One-command local web application stack (PostgreSQL 16 + Go API + Go Worker + Next.js SPA on :3000)
docker-up:
	docker compose --env-file /dev/null -f compose.yaml up --build -d

docker-down:
	docker compose --env-file /dev/null -f compose.yaml down

docker-reset:
	docker compose --env-file /dev/null -f compose.yaml down -v
	docker compose --env-file /dev/null -f compose.yaml up --build -d

docker-logs:
	docker compose --env-file /dev/null -f compose.yaml logs -f web worker
