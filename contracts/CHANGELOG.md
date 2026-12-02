# 契约变更记录

契约、`config/`、`exchange/pkg/` 的每次改动记一条。只加不改：已有字段的含义不变。

## 2026-12-02 #5（向后兼容）

交易时段与风控修订（见 Project `docs/trading-rules-revision.md`）：

- `config/market.json`：默认连续交易改为北京时间 **21:30–次日 04:30**（`sessions.continuous`）；`post_match_resume_minutes` 默认 **5**；去掉 `breakers`；保留并强调 `price_limits_pct`（涨跌停）；新增 `resume_reprice` 默认做市复牌定价策略。
- `ports.SessionControl`：新增 `MarketRules` / `SetMarketRules`（可配置时段与涨跌停幅度）。
- `types.SymbolState`：新增 `resume_countdown_sec`；新增停牌原因 `post_match_resume`；移除熔断原因 `breaker_12` / `breaker_20`（旧值不再产生）。
- `types.Match`：新增可选 `winner`、`players[]`（注入赛果/KDA，供复牌定价钩子）。
- `types.ReferencePrice.source.kind`：新增 `resume_reprice`。
- Admin：`GET/PUT /admin/v1/market-rules`；`GET /admin/v1/symbols/{code}/status` 附带复牌倒计时与 market_rules。
- 撮合引擎不再叠加盘中熔断；限价带仍由事前风控强制。

## 2026-11-29 #1（向后兼容）

- `exchange/pkg/ports`：`Deps` 新增两个字段。
  - `DB *sql.DB`：共享的 SQLite 连接，已建好 `contracts/db/schema.sql` 的全部表。模块只写分给自己的表。
    测试里用 `store.OpenMemory()`（包 `esm/exchange/internal/store`）得到一个带同样表结构的内存库。
  - `MM ports.MMClient`：只给做市模块。`PlaceOrder`、`CancelOrder`、`CancelAll`、`OpenOrders` 里传入的账户会被忽略，
    一律按 `mm_<标的代码>` 账户执行；`Inventory`、`RequestReserveTopUp` 同理。
- `exchange/pkg/ports`：`Risk.PreTrade` 的参数改为 `RiskInput` 结构体（多了账户与未成交买单数量）。
  只有 engine 调用它，其他模块不受影响。
- 新增共享基础包 `exchange/internal/store`（`Open`、`OpenMemory`、`Tx`、`Schema`）。`bus`、`clock`、`config`、`store`
  这四个基础包任何模块都可以引用；“不引用别的模块的 internal”指的是业务模块之间。
- 路由归属提醒：`openapi.yaml` 里每个路径只由 tag 对应的模块注册，重复注册会让进程启动时崩溃。
  gateway 注册 auth、symbols、trading、account 四组和 `/internal/v1/*`、`/api/v1/data/*`；marketdata 注册 market 组和 `/ws`。

## 2026-11-29 #2（向后兼容）

已有接口的方法签名没有改。`Trading`、`MarketState`、`Ledger`、`Halt` 的参数与以前相同，做市测试里的 `MMClient` 替身和社区测试里的 `Ledger` 替身不用改。

新增，都不嵌进上面那几个接口：

- `ports.AccountActivity`：`Orders`、`Fills`、`Preview`。引擎实现它。网关把 `Deps.Trading` 转成这个接口来查委托和预估。做市模块不用实现。
- `ports.LiveTicker`：引擎自己的 `Ticker`。不是 `MarketState` 的一部分，行情模块继续用自己从总线上攒出来的 ticker。
- `ports.Scheduler`：`MarketState` 加上 `AddStock`、`SetSchedule`。只有盘段模块拿它来驱动撮合。
- `ports.LedgerOps`：在 `Ledger` 之外补 `AccountByNickname`、`EnsureSystemAccount`、`Grant`、`Issue`、`OrderFee`、`Reserve`、`FreezeTx`、`ReleaseTx`、`ApplyTradeTx`、`ResetFreezes`、`SnapshotEquity`、`EquityCurve`。具体账本同时实现两个接口。
- `SessionControl` 追加方法（原有的 `Halt` 五个参数不变）：`PublishRPs`、`HaltUntil`（多了比赛编号和预计复牌时间）、`Close`、`Halts`、`ReferencePrices`、`NextMatch`、`LastSettlement`。后台模块调用这些方法，不用自己实现。
- `POST /internal/v1/reconcile`：内部令牌，返回 `{"ok":true,"problems":[]}`。定义写在 `internal-api.yaml`。
- 表 `halt_events` 增加 `expected_resume_ms INTEGER NOT NULL DEFAULT 0`。不写这一列的插入语句仍然合法。
- `types.TS` 的 JSON 多接受 `null` 和 `""`，都当成 0。整数毫秒的读写不变。
- 新类型：`OrderPreview`、`Fill`、`SessionClose`、`EquityPoint`。`ReferencePrice` 增加仅供上市请求使用的 `PrevClose`（`json:"-"`，不会出现在已发布的参考价里）。

## 2026-11-29 #3（向后兼容）

用户确认上市日改为选手出道日，价 100。日结公式系数没有改。

- `config/symbols.json`：BIN 的 `listing_baseline` 从 `2026-01-14` 改为 `2019-02-25`。依据是 Leaguepedia 清洗结果里 BIN 最早一局 `LDL/2019 Season/Spring Season_Week 1_1_1`（UTC 2019-02-25 03:54:00，北京时间同日 11:54）。多了说明字段 `listing_baseline_source`，旧代码只读 `listing_baseline` 不受影响。
- `config/event_tiers.json`：原有的赛事等级 `rules` 没改。新增 `price_shocks`，叠在日结底盘上，同一事件只计一次，多日则把冲击摊开。上涨 S +25%（5 个交易日）、A +12%（3 日）、B +4%（1 日）；下跌 heavy −18%（3 日）、medium −10%（2 日）、light −4%（1 日）。
- 新增 `config/params.v2.json`。日结数字与 `params.v1.json` 相同，并登记“上市日=出道日、交易所用序列末端 B/RP、冲击表在 event_tiers.json”。`params.v1.json` 按它自己的约定没有原地改。结算默认仍加载 v1，要改用 v2 需显式指定。
- `contracts/fixtures/symbol_view.json` 里的 `2026-01-14` 不动：那是需求文档 3.9 演示 K 线的起点，文件头已写明不是 BIN 的真实价格。

## 2026-11-29 #4（向后兼容）

`config/event_tiers.json` 的 `price_shocks` 改成与结算侧 `event_impacts.json`、`proposed_config_sync.json` 同一张表。原先按档位一个百分比、再摊到多日的写法作废。现在每条事件是日结之后对 B 的一次乘法冲击，同一 `event_id` 不重复，同一天合成绝对值不超过 45%。赛事等级 `rules` 没改。

| 键 | pct |
|---|---|
| S_worlds_champion | +0.35 |
| S_worlds_fmvp | +0.25 |
| A_msi_champion | +0.20 |
| A_first_stand_champion | +0.18 |
| A_lpl_playoffs_champion | +0.15 |
| A_finals_mvp | +0.12 |
| B_regular_first | +0.06 |
| B_cup_champion | +0.05 |
| B_allpro_first | +0.04 |
| B_highlight_series | +0.03 |
| B_allpro_second | +0.02 |
| N_worlds_runner_up | −0.12 |
| N_msi_runner_up | −0.10 |
| N_performance_collapse_heavy | −0.08 |
| N_loss_streak_5 | −0.07 |
| N_playoffs_runner_up | −0.06 |
| N_performance_collapse_medium | −0.05 |
| N_loss_streak_3 | −0.04 |
| N_performance_collapse_light | −0.03 |

## 2026-11-29 #5（向后兼容）

- `cmd/exchange` 新增 `-now`（RFC3339）：用 `clock.Simulated` 把交易所时钟锚到该时刻后随墙钟推进，便于盘外联调连续竞价。
- `internal/app.Build` 把已创建的 marketdata 赋给 `Deps.Data`（原先为 nil，社区等读行情的模块拿不到 ticker）。
