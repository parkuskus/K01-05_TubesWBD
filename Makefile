.PHONY: generate migrate import-m1 run worker seed-bench test test-unit test-integration setup-test-dbs frontend-install frontend-dev frontend-build frontend-start frontend-test frontend-check

generate:
	go run github.com/a-h/templ/cmd/templ@v0.3.960 generate

migrate:
	go run ./cmd/migrate

import-m1:
	go run ./cmd/import-m1

run:
	go run ./cmd/web

worker:
	go run ./cmd/worker

seed-bench:
	go run ./cmd/seedbench

test:
	go test -race ./...

test-unit:
	PLATFORM_TEST_DATABASE_URL= TEST_PLATFORM_DATABASE_URL= TARGET_TEST_DATABASE_URL= TARGET_TEST_DATABASE_B_URL= BENCHMARK_DATABASE_URL= BENCHMARK_TARGET_DATABASE_URL= MIGRATION_READONLY_TEST_DATABASE_URL= TELEMETRY_TEST_DATABASE_URL= go test -race -count=1 ./cmd/... ./db/migrations/... ./internal/...

test-integration:
	go test -p 1 -race -count=1 -v ./db/migrations/... ./internal/...

setup-test-dbs:
	bash ./scripts/setup-test-dbs.sh

frontend-install:
	cd frontend && npm ci

frontend-dev:
	cd frontend && npm run dev

frontend-build:
	cd frontend && npm run build

frontend-start:
	cd frontend && npm run start

frontend-test:
	cd frontend && npm run test

frontend-check:
	cd frontend && npm run lint && npm run typecheck && npm run test && npm run build
