// Package exchange pins the third-party modules approved for this Go module,
// so every worker builds against the same versions. Add a dependency here
// (and in go.mod) only through the owner of the core chain.
//
//	github.com/gorilla/websocket  BSD-2-Clause  WebSocket hub (marketdata)
//	modernc.org/sqlite            BSD-3-Clause  pure-Go SQLite driver (dev profile storage)
//	github.com/shopspring/decimal MIT           used by third_party/orderbook
//	github.com/emirpasic/gods     BSD-2-Clause  used by third_party/orderbook
package exchange

import (
	_ "github.com/gorilla/websocket"
	_ "modernc.org/sqlite"
)
