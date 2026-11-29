.PHONY: build test test-sqlite vet docker-build up down

build:
	npm --prefix web run build
	go build -tags embed -o edition ./cmd/edition

test:
	go test ./...
	npm --prefix web test -- --run

# Run the Go suite on SQLite; each test gets a fresh database file.
test-sqlite:
	EDITION_TEST_DATABASE_URL=sqlite: go test ./...

vet:
	go vet ./...

docker-build:
	docker compose build

up:
	docker compose up -d

down:
	docker compose down
