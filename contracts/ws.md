# WebSocket 行情与私有推送

端点：`ws://<gateway>/ws`（模块 marketdata）。消息体全部是 JSON，字段约定与 `openapi.yaml` 相同（金额为字符串、时间为毫秒）。

## 订阅

```json
{"op":"subscribe","channels":["ticker:100001","depth:100001","trade:100001","kline:100001:1m","state:100001","alert:100001"]}
{"op":"unsubscribe","channels":["kline:100001:1m"]}
{"op":"auth","token":"<bearer token>"}
{"op":"ping"}
```

- 单连接最多订阅 20 个标的（文档 8.3），超出返回 `{"op":"error","code":"too_many_symbols"}`。
- `auth` 成功后自动收到私有频道 `orders` 和 `fills`，不需要订阅。
- 应答：`{"op":"subscribed","channels":[...]}`、`{"op":"authed","account_id":"u_1"}`、`{"op":"pong","ts":...}`。

## 推送信封

```json
{"ch":"trade:100001","type":"update","seq":1287,"ts":1764408000123,"data":{}}
```

| 字段 | 含义 |
|---|---|
| `ch` | 频道名 |
| `type` | `snapshot`（订阅后第一条，或重置）或 `update` |
| `seq` | 该标的撮合事件序号，单调递增；`ticker`、`kline`、`alert` 沿用触发它的事件序号 |
| `ts` | 服务端发送时间 |
| `data` | 见下表 |

## 频道

| 频道 | data 类型（openapi.yaml） | 频率 | snapshot 内容 |
|---|---|---|---|
| `ticker:{code}` | `Ticker` | 有变化时每 500ms 至多一次 | 当前 Ticker |
| `depth:{code}` | `DepthSnapshot`（十档全量，前端自取五档） | 500ms 聚合 | 当前盘口 |
| `trade:{code}` | `Trade` | 逐笔实时 | 最近 50 笔，`data` 为数组，旧→新 |
| `kline:{code}:{interval}` | `Kline`（当前未收线的那根，或刚收线的那根） | 有成交时每 500ms 至多一次 | 不发，历史走 REST |
| `state:{code}` | `SymbolState` | 状态变化即发 | 当前状态 |
| `alert:{code}` | `Alert` | 触发即发简版；模型版用相同 `id` 再发一次，前端静默替换 | 不发 |
| `orders`（私有） | `Order` | 订单任何变化 | 不发，历史走 REST |
| `fills`（私有） | `Fill` | 每笔成交 | 不发 |

## 断线重连

重连后带上本地最后的 seq：

```json
{"op":"subscribe","channels":["trade:100001"],"last_seq":{"100001":1287}}
```

- 差距不超过服务端缓存（每标的最近 1000 条撮合事件）：补发缺失的 `update`。
- 否则下发 `type=snapshot` 并重置，客户端丢弃本地状态。

## 停牌提示

`state` 频道的 `phase=halted` 时，页头必须强提示，并用 `halt_reason`、`resume_at`（0 表示待定）给出预计复牌时间。
`low_info=true` 时在标的页标注“本场预期胜率悬殊，结算贡献有限”。
