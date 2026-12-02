.PHONY: test build run web settlement-test dev dev-web dev-exchange docker-exchange docker-up docker-up-web

# Prefer npm/turbo from repo root when Node is available:
#   npm install && npm run dev
# Makefile targets below stay for Go/Python-only workflows and Docker.

test: settlement-test
	cd exchange && GOTOOLCHAIN=local go vet ./pkg/... ./internal/... ./cmd/... && GOTOOLCHAIN=local go test ./...

settlement-test:
	cd settlement && python3 -m unittest discover -s tests

build:
	cd exchange && GOTOOLCHAIN=local go build -o bin/exchange ./cmd/exchange

run: build
	cd exchange && ./bin/exchange -addr :8080 -config ../config -data ./var

web:
	cd web && npm install && npm run build

dev:
	npm run dev

dev-web:
	npm run dev:web

dev-exchange:
	npm run dev:exchange

docker-exchange:
	docker build -f exchange/Dockerfile -t esm-exchange:local .

docker-up:
	docker compose up --build exchange

docker-up-web:
	docker compose --profile web up --build
