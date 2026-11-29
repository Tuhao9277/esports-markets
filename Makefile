.PHONY: test build run web settlement-test docker-exchange docker-up docker-up-web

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

docker-exchange:
	docker build -f exchange/Dockerfile -t esm-exchange:local .

docker-up:
	docker compose up --build exchange

docker-up-web:
	docker compose --profile web up --build
