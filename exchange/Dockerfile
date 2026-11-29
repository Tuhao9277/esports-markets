# syntax=docker/dockerfile:1
# Build from repo root: docker build -f exchange/Dockerfile -t esm-exchange .

FROM golang:1.22-bookworm AS build
WORKDIR /src
COPY exchange/go.mod exchange/go.sum ./
RUN GOTOOLCHAIN=local go mod download
COPY exchange/ ./
RUN GOTOOLCHAIN=local CGO_ENABLED=0 go build -o /out/exchange ./cmd/exchange

FROM debian:bookworm-slim
RUN apt-get update \
  && apt-get install -y --no-install-recommends ca-certificates curl \
  && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /out/exchange /app/exchange
COPY config /app/config
COPY exchange/docker-entrypoint.sh /app/docker-entrypoint.sh
RUN chmod +x /app/docker-entrypoint.sh \
  && mkdir -p /app/var/marketdata/backfill \
  && useradd --system --uid 10001 --home /app esm \
  && chown -R esm:esm /app
USER esm
ENV ESM_INTERNAL_TOKEN=dev-internal \
    ESM_ADDR=:8080 \
    ESM_CONFIG=/app/config \
    ESM_DATA=/app/var \
    ESM_WEB=
EXPOSE 8080
VOLUME ["/app/var"]
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD curl -fsS "http://127.0.0.1${ESM_ADDR}/healthz" || exit 1
ENTRYPOINT ["/app/docker-entrypoint.sh"]
