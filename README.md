# esports-markets

电竞选手虚拟股模拟交易平台。需求见 `docs/requirements-and-tech-plan.md`，实施计划见 `docs/system-plan.md`，
公式口径与待决问题见 `docs/bin-requirements-analysis.md`（三者都在 Project store 的 `docs/` 下）。

当前状态：**核心链路可运行**。撮合、盘段、风控、账务和网关已经接上，`cmd/exchange` 会把它装进一个进程。用内部接口上市之后，可以注册、下单、查持仓并对账。行情、做市报价、异动、社区、流动性和后台仍由各自的模块实现。

## 目录

| 目录 | 语言 | 内容 |
|---|---|---|
| `contracts/` | — | 接口与数据契约（REST、WebSocket、内部接口、数据接口、JSON Schema、表结构、样例） |
| `config/` | JSON | 算法参数（按版本）、交易规则、已上市标的、赛事等级映射 |
| `exchange/` | Go 1.22 | 交易所：撮合、盘段与停牌、风控、账务、网关、行情、做市、异动、社区、流动性、后台 |
| `settlement/` | Python 3.12 | 数据采集、校验、结算、B/RP 发布、数据接口 |
| `web/` | TypeScript + React + Vite | 用户端与后台页面，图表用 lightweight-charts |

`exchange/` 内部：`pkg/types`（领域类型，契约的 Go 镜像）、`pkg/ports`（模块间接口）、`internal/<模块>`、
`cmd/exchange`（开发档单进程入口）、`third_party/orderbook`（MIT，撮合订单簿内核，来源见该目录 `SOURCE.md`）。

## 运行与测试

```bash
make test          # Go vet + 单元测试，Python 公式测试（含需求文档 3.3、3.9 的算例）
make run           # 起交易所 :8080，curl localhost:8080/healthz
make web           # 安装前端依赖并构建；开发用 cd web && npm run dev（:5173，代理到 :8080）
```

需要 Go 1.22+、Python 3.12+、Node 22+。Go 依赖固定在 `exchange/go.mod`，构建时设 `GOTOOLCHAIN=local`
以免自动下载更新的工具链。

## 约定

- 价格与金额：内部整数分；JSON 里是两位小数的字符串（`"102.52"`）。时间：Unix 毫秒。交易日：Asia/Shanghai。
- 行情、做市、异动、社区、流动性、后台只依赖 `pkg/types` 和 `pkg/ports`，不引用别的模块的 `internal`。`internal/app` 和 `cmd/exchange` 负责把实现装到一起。时间一律走 `ports.Clock`，不直接调 `time.Now()`。
- 结算只发布 B 与 RP；交易所不接受其他改价手段。做市模块拿不到比赛数据。
- 每个模块只改自己的目录。`contracts/`、`config/`、`exchange/pkg/`、`exchange/go.mod`、`exchange/cmd/` 的改动先提给协调者。
- 数据来源：历史数据来自 Leaguepedia（CC BY-SA 3.0），展示处须注明出处。回填的模型 K 线必须标注“模拟数据”。
- 进行中对局（停牌信号）：`settlement/esm_settlement/live.py`，配置 `config/live_match.json`；`python3 -m esm_settlement live-status`。默认 LoL Esports `getLive`（无需 CI secret）；PandaScore 为可选备用。说明见 `settlement/esm_settlement/sources.md`。
