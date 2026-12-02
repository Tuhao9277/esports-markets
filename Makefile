.PHONY: test build run web settlement-test dev dev-web dev-exchange

# Prefer npm/turbo from repo root when Node is available:
#   npm install && npm run dev
# Makefile targets below stay for Go/Python-only workflows.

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
