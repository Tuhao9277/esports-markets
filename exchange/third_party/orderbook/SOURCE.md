# third_party/orderbook

Vendored copy of https://github.com/i25959341/orderbook at commit
`0d883ab1157580d58ba9f2b9c537a3363310231c` (2025-04-04). License: MIT, see
`LICENSE` and `AUTHORS` in this directory.

It is vendored rather than required in go.mod because the upstream module
path is the bare name `orderbook`, which `go get` cannot resolve.

Used only through `internal/engine` as the price-time-priority book for
continuous matching. Do not edit these files; put changes in the adapter.
