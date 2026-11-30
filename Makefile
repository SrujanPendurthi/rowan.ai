.PHONY: db-up test test-go test-bff test-short test-web install-bff

db-up:
	docker compose up -d --wait db

test: test-go test-bff test-web

test-go:
	ROWAN_TEST_DATABASE_URL=postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable go test ./... -race -count=1

install-bff:
	cd apps/bff && npm ci

test-bff: install-bff
	cd apps/bff && npm run typecheck && ROWAN_TEST_DATABASE_URL=postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable npm test

test-short:
	go test ./... -short

test-web: install-bff
	cd apps/web && npm ci && npm run typecheck && npm test
