# 整体实施计划

依据：[需求文档与技术方案](requirements-and-tech-plan.md)。公式口径、文档里的矛盾点和 BIN 的数据结论见 [BIN 需求分析](bin-requirements-analysis.md)，这里不重复。

用户已确认（2026-11-29）：上市日是选手出道日，价 100。BIN 的出道日按 Leaguepedia 首场记录为 **2019-02-25**（北京时间）。到 2026-11-29 的走势在日结底盘上叠加 `config/event_tiers.json` 的 `price_shocks`。交易所上市用这条序列的末端 B 与 RP。详见 [价格模拟规则](pricing-simulation-rules.md)。

代码骨架与契约已落在 `code/`，能编译、能跑测试；业务模块尚未实现。

## 1. 总体结构

三个进程，语言按文档 8.9：撮合与行情用 Go，结算与算法用 Python，看盘用 lightweight-charts。

| 进程 | 目录 | 端口 | 职责 |
|---|---|---|---|
| 交易所（Go） | `code/exchange/` | 8080 | 撮合、盘段与停牌、风控、账务、网关、行情、做市、异动、社区、流动性、后台 |
| 结算服务（Python） | `code/settlement/` | 8090 | 数据采集与校验、Elo 与位置分布、结算、B/RP 发布、赛事与结算披露接口 |
| 前端（React） | `code/web/` | 5173 | 用户端与后台页面，只访问网关 |

两条硬约束照文档执行：结算只发布 B 与 RP，交易所不接受其他改价手段；做市模块只能拿到已发布的 RP 和公开盘口，拿不到比赛数据。

## 2. 模块与接口

交易所内部每个模块一个目录，只依赖 `exchange/pkg/types`（领域类型）和 `exchange/pkg/ports`（模块间接口），通过事件总线和接口协作，不互相引用内部代码。

| 模块 | 目录 | 输入 | 输出 |
|---|---|---|---|
| engine 撮合 | `exchange/internal/engine` | 下单/撤单、盘段指令 | 事件 `order` `trade` `depth` `state`；接口 `Trading`、`MarketState` |
| session 盘段与停牌 | `exchange/internal/session` | 时钟、赛程、已发布的 RP | 集合竞价、涨跌停、熔断、停牌矩阵；事件 `rp` `halt`；接口 `SessionControl` |
| risk 事前风控 | `exchange/internal/risk` | 委托、标的状态、持仓 | 通过或拒单原因；接口 `Risk` |
| ledger 账务 | `exchange/internal/ledger` | 冻结、成交、划转 | 账户、持仓、复式分录、对账；接口 `Ledger` |
| gateway 网关 | `exchange/internal/gateway` | HTTP | 鉴权、交易与账户接口、内部接口、代理结算服务 |
| marketdata 行情 | `exchange/internal/marketdata` | 事件 `order` `trade` `depth` `state` `rp` `alert` | 行情 REST、WebSocket、K 线；接口 `MarketData` |
| mm 做市 | `exchange/internal/mm` | 接口 `MMClient`、事件 `rp` `state` `trade` | 双边报价、库存控制、储备补充；事件 `mm_quote` |
| alerts 异动 | `exchange/internal/alerts` | 事件 `trade` `depth` `state` `rp` `halt` `mm_quote` | FactCard、归因、模板话术；事件 `alert` |
| liquidity 流动性 | `exchange/internal/liquidity` | 事件 `trade` `depth` `order` | LQ、ACT、A/B/C 分级 |
| social 社区与榜单 | `exchange/internal/social` | 接口 `MarketData`、`Ledger` | 讨论、关注、热度、六个榜单 |
| admin 后台 | `exchange/internal/admin` | 接口 `SessionControl`、`Ledger` | 参数版本、手动停牌、风控动作、审计日志 |
| settlement 结算 | `settlement/esm_settlement` | 赛事数据源、交易所收盘价 | 结算记录、B/RP、赛程、数据接口 |
| web 前端 | `web/src` | 网关 REST 与 WebSocket | 页面 |

契约全部在 `code/contracts/`，是唯一事实来源：

| 契约 | 文件 | 谁实现 → 谁用 |
|---|---|---|
| 对外 REST | `contracts/openapi.yaml` | Go 各模块 → 前端 |
| WebSocket | `contracts/ws.md` | marketdata → 前端 |
| 内部接口（上市、赛程、B/RP、数据侧停牌） | `contracts/internal-api.yaml` | 交易所 → 结算服务 |
| 数据接口（比赛、选手数据、结算披露） | `contracts/data-api.yaml` | 结算服务 → 前端（经网关代理） |
| 结算记录、清洗后数据、历史回填、FactCard | `contracts/schemas/*.schema.json` | 结算服务、alerts |
| 表结构与表的归属 | `contracts/db/schema.sql` | Go 各模块 |
| 报文样例 | `contracts/fixtures/*.json` | 联调与 mock |
| 算法参数、交易规则、标的、赛事等级 | `code/config/*.json` | 全部 |

代码里的镜像：Go 类型 `exchange/pkg/types`、Go 接口 `exchange/pkg/ports/ports.go`、TypeScript 类型 `web/src/api/types.ts`、Python 公式 `settlement/esm_settlement/formulas.py`（已实现，文档 3.3、3.9 的算例已写成测试）。

通用约定：价格与金额内部是整数分，JSON 里是两位小数的字符串；时间是 Unix 毫秒；交易日按 Asia/Shanghai；所有模块用注入的时钟，方便用模拟时间回放比赛日。

## 3. 撮合引擎选型

结论：订单簿内核复用 **[i25959341/orderbook](https://github.com/i25959341/orderbook)（MIT）**，固定在提交 `0d883ab`，源码放在 `exchange/third_party/orderbook`；集合竞价、盘段、停牌、熔断、风控、WAL 自己写。

| 项目 | 许可证 | 最近提交 | 结论 |
|---|---|---|---|
| i25959341/orderbook | MIT | 2025-04 | **选用**。Go，约 900 行，价格优先时间优先，限价、市价、撤单、盘口、JSON 快照；自带测试在本机通过。用十进制库运算，不用浮点 |
| geseq/orderbook | MIT | 2026-07 | 备选。功能更多、更快，但作者在 README 里写明是实验性质、不建议直接用，且要求 Go 1.23 |
| yzimhao/trading_engine | BSD-2-Clause | 2025-12 | 不用。完整交易所，绑定 RocketMQ、Redis、GORM，为币币现货设计，没有盘段、集合竞价、停牌 |
| robaho/go-trader | GPL-3.0 | 2026-06 | 不用。许可证有传染性 |
| gitbitex/gitbitex-spot、Pantelwar/matching-engine、fmstephe/matching_engine | 无许可证 | — | 不能用 |

没有找到一个开源项目同时具备 A 股式集合竞价、停牌矩阵和以 RP 为基准的价格笼子，所以能复用的只有连续竞价的订单簿这一层。内核藏在 engine 的适配层后面，文档要求的自成交拦截、市价单最多穿 5 档、整数分都在适配层做；如果内核不合用，换掉它不影响其他模块。

## 4. 基础设施取舍

文档列的是 PostgreSQL、Redis、ClickHouse、Kafka。现阶段先做**开发档**：单进程、内嵌 SQLite、进程内事件总线、订单簿 WAL 写本地文件，不需要装任何服务就能跑和测试。接口按生产档留好（事件名即 Kafka 主题名，SQL 保持可移植），到第 5 个里程碑再换。这是偏离文档的地方，见第 7 节问题 2。

## 5. 里程碑

| 里程碑 | 交付 | 验收 |
|---|---|---|
| M1 BIN 上市可交易 | 真实数据回填出 BIN 的 B 与 RP；连续竞价撮合、事前风控、账务、交易接口；BIN 上市；做市基础报价；行情（盘口、逐笔、K 线）；BIN 详情页与下单 | 注册 → 从做市商买入 BIN → 持仓和流水正确、对账平；B 和 RP 能逐步追溯到真实比赛数据 |
| M2 盘段与结算闭环 | 交易日历、三种集合竞价、涨跌停、三级熔断、停牌矩阵、赛果盘；结算状态机与发布；每日 RP 滚动 | 用模拟时钟回放一个真实比赛日：赛前停牌、赛后发布 RP、集合竞价、复牌，时序无事故 |
| M3 做市与行情完整 | A-S 报价全量、库存限额、储备补充、做市考核；多周期 K 线、断线补发；LQ、ACT、分级、C 级定时竞价 | 做市覆盖率与价差达到文档 5.5；断线重连不丢行情 |
| M4 运营功能 | 异动解读、社区、榜单、后台、结算复核、事后风控、生命周期（询价、首 5 日、ST、转会、退市） | 文档 7.1、7.2 的模块全部可用 |
| M5 扩容与生产档 | LPL 与 LCK 约 200 个标的、代码分配、PostgreSQL 等生产组件、压测 | 文档 8.2 的延迟与吞吐目标 |

二期（预测市场、期权）和多游戏不在本计划内。

## 6. 可并行开发的模块

契约已固定，下面每块可以交给一个 worker，各自只改自己的目录，用 `contracts/fixtures` 和假实现自测。

| 并行块 | 目录 | 照着写的接口 | 依赖 |
|---|---|---|---|
| A 数据与结算 | `code/settlement/`，数据写 `data/bin/` | `internal-api.yaml`（调用方）、`data-api.yaml`（实现方）、`schemas/settlement`、`player_game_stats`、`match`、`value_day`，公式 `formulas.py`，参数 `config/params.v1.json` | 无；在 M1 的关键路径上 |
| B 前端 | `code/web/` | `openapi.yaml`、`ws.md`、`data-api.yaml`、`src/api/types.ts`、`fixtures` | 无，先对着样例做 |
| C 行情 | `code/exchange/internal/marketdata/` | `ports.MarketData`、总线事件、`openapi.yaml` 的 market 部分、`ws.md`、`klines` 表、`value_day`（导入回填日 K） | 无，用合成事件测试 |
| D 做市 | `code/exchange/internal/mm/` | `ports.MMClient`、事件 `rp` `state` `trade`、`config/market.json` 的 `market_maker`、`mm_quotes` 表 | 无，用假的 `MMClient` 测试 |
| E 异动 | `code/exchange/internal/alerts/` | 总线事件、`schemas/fact_card`、`openapi.yaml` 的 alerts 部分、`config/market.json` 的 `alerts` | 无；模型话术等问题 6 |
| F 社区、榜单、流动性 | `code/exchange/internal/social/`、`internal/liquidity/` | `openapi.yaml` 的 social、boards、liquidity 部分 | 榜单要读行情与账务接口，可先用假实现 |
| G 后台 | `code/exchange/internal/admin/` | `openapi.yaml` 的 admin 部分、`ports.SessionControl`、`ports.Ledger` | 建议放到 M2 之后 |

核心链路由一个人串行做，不拆：engine、session、risk、ledger、gateway、`cmd/exchange` 的装配，以及契约、`config/`、`exchange/pkg/`、`go.mod` 的维护。

建议的先后：A、B、C、D 现在就开，它们决定 M1；E、F 可以同时开，但不卡 M1；G 最后。

并行的规矩：现在没有代码仓库，所有人直接写 Project store。每个 worker 只写自己的目录；要改契约、配置或公共类型，先提给协调者，由核心链路负责人改。每个 Go 模块对外只有 `New(deps ports.Deps)` 一个构造函数和 `ports.Module` 三个方法，装配代码不需要 worker 动。

## 7. 需要用户决定的问题

公式和规则层面的问题（24 条，能给默认做法的都给了）在 [BIN 需求分析](bin-requirements-analysis.md) 第 3 节。系统层面的是下面这些；每条都有默认做法，不回复就按默认做。

1. **代码仓库。**现在没有仓库，多人并行只能靠“各写各的目录”。建议建一个 GitHub 仓库，之后走分支和 PR。默认：继续写 store。
2. **基础设施。**现在就上 PostgreSQL、Kafka、Redis、ClickHouse，还是先用开发档（SQLite、进程内总线）？默认：开发档，M5 再换。
3. **实时数据源。**文档要求赛后 5 分钟结算，这需要赛事官方或数据商的实时接口（L1），目前没有。Leaguepedia 由社区人工维护，更新时间没有保证（本次没有测延迟），而且没有 15 分钟对位差。没有 L1 就只能做文档 8.6 说的“延迟结算”版本。默认：先按延迟结算做，流水线按 5 分钟窗口设计，接口留给 L1。
4. **姓名与肖像授权。**文档第 9 章要求未授权时只能用代号和抽象头像。现在标的直接叫 BIN，并显示真实战队名。默认：内部开发阶段用真实 ID，不用任何肖像和队标；对外前必须解决。
5. **标的范围。**何时从 BIN 扩到 LPL 与 LCK 全部约 200 个标的？默认：M1 到 M4 只上 BIN（结构上随时可加），M5 扩容。
6. **异动解读用不用大模型。**文档要求模板版先出、模型版 3 秒内替换。用哪个模型、谁提供密钥？默认：只做规则引擎和模板话术，模型接口留空。
7. **实名与未成年人限制。**文档要求实名认证。默认：开发阶段用昵称登录，不做实名。
8. **二期。**预测市场和期权是否纳入？默认：不做。
