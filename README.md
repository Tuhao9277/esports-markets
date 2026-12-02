# esports-markets

电竞选手虚拟股模拟交易平台。需求见 `docs/requirements-and-tech-plan.md`，实施计划见 `docs/system-plan.md`，
公式口径与待决问题见 `docs/bin-requirements-analysis.md`。

当前状态：**核心链路可运行**。撮合、盘段、风控、账务和网关已经接上，`cmd/exchange` 会把它装进一个进程。用内部接口上市之后，可以注册、下单、查持仓并对账。行情、做市报价、异动、社区、流动性和后台仍由各自的模块实现。

## 目录

| 目录 | 语言 | 内容 |
|---|---|---|
| `contracts/` | — | 接口与数据契约（REST、WebSocket、内部接口、数据接口、JSON Schema、表结构、样例） |
| `config/` | JSON | 算法参数（按版本）、交易规则、已上市标的、赛事等级映射 |
| `exchange/` | Go 1.22 | 交易所：撮合、盘段与停牌、风控、账务、网关、行情、做市、异动、社区、流动性、后台 |
| `settlement/` | Python 3.12 | 数据采集、校验、结算、B/RP 发布、数据接口 |
| `web/` | TypeScript + React + Vite | 用户端与后台页面，图表用 lightweight-charts |
| `examples/` | JSON | 联调用样例（如 BIN 上市请求体） |

`exchange/` 内部：`pkg/types`（领域类型，契约的 Go 镜像）、`pkg/ports`（模块间接口）、`internal/<模块>`、
`cmd/exchange`（开发档单进程入口）、`third_party/orderbook`（MIT，撮合订单簿内核，来源见该目录 `SOURCE.md`）。

根目录用 **npm workspaces + Turborepo** 管 JS 包与统一启动；Go / Python 通过各自目录里的薄 `package.json` 脚本接入 turbo（壳出 `go` / `python3`），源码布局不变。

## 本地启动（Turborepo）

需要 Node 22+、Go 1.22+、Python 3.12+。Go 依赖固定在 `exchange/go.mod`，构建时设 `GOTOOLCHAIN=local`。

```bash
npm install                 # 装根依赖（turbo）+ web workspace

npm run dev                 # 同时起 exchange :8080 + web :5173
npm run dev:web             # 仅前端（Vite，代理到 :8080）
npm run dev:exchange        # 仅交易所
npm run dev:settlement      # 仅结算 data-api :8090
npm run dev:all             # web + exchange + settlement

npm run build               # turbo：web dist + exchange 二进制
npm test                    # turbo：Go / Python / web 测试
```

等价过滤写法：`npx turbo run dev --filter=@esm/web --filter=@esm/exchange`。

未设 `ESM_INTERNAL_TOKEN` 时内部令牌默认为 `dev-internal`。可选盘外联调：在 `dev:exchange` 前 export 或给 `go run` 加 `-now "…"`（见 `exchange/cmd/exchange`）。

## Makefile / 单包命令

```bash
make test          # Go vet + 单元测试，Python 公式测试
make run           # 起交易所 :8080，curl localhost:8080/healthz
make web           # 安装前端依赖并构建；开发也可用 npm run dev:web
make build         # 仅编译 exchange 二进制
```

`cd web && npm run dev`、`cd exchange && GOTOOLCHAIN=local go run ./cmd/exchange …` 仍然可用。

关键参数 / 环境变量：

| 项 | 说明 |
|---|---|
| `-addr` | 监听地址，默认 `:8080` |
| `-config` | 共享配置目录，默认 `../config` |
| `-data` | SQLite 与模块文件目录，默认 `./var`（库文件 `exchange.db`） |
| `-web` | 静态前端目录；空或不存在则不挂载 |
| `-now` | 可选 RFC3339 模拟时钟起点（如 `2026-11-29T10:00:00+08:00`） |
| `ESM_INTERNAL_TOKEN` | 内部 API 令牌；未设时默认 `dev-internal` |
| `ESM_DATA_API` | 结算 data-api 地址，默认 `http://127.0.0.1:8090`（网关反代 `/api/v1/data/`） |
| `ESM_ADMIN_TOKEN` | 后台令牌（可选） |

可选：把日 K 回填 JSON 放到 `exchange/var/marketdata/backfill/*.json`，进程启动时会导入为模拟 1d K 线。

默认上市：`config/listings/*.json` 在交易所启动时自动挂牌（幂等）。仓库已带 BIN（`config/listings/bin.json`），所以 `npm run dev` / 空库启动后无需再 curl。手动补挂或联调仍可用：

```bash
curl -X POST http://127.0.0.1:8080/internal/v1/listings \
  -H "Content-Type: application/json" \
  -H "X-Internal-Token: dev-internal" \
  --data-binary @examples/listing-bin.json
```

## Docker

仓库根目录 `docker-compose.yml`（交易所必选，前端用 profile `web`）保持可用：

```bash
docker compose up --build exchange
ESM_NOW=2026-11-29T10:00:00+08:00 docker compose up --build exchange
docker compose --profile web up --build
```

等价 Makefile：`make docker-up` / `make docker-up-web`。

容器内默认：`ESM_INTERNAL_TOKEN=dev-internal`，数据卷 `exchange-data` → `/app/var`。上市命令与本地相同（对宿主机 `localhost:8080`）。日 K 回填可挂载：

```yaml
# 在 compose 的 exchange.volumes 中取消注释并改路径，例如：
# - ./data/bin/settlement/value_days.json:/app/var/marketdata/backfill/bin_value_days.json:ro
```

单独构建镜像：

```bash
docker build -f exchange/Dockerfile -t esm-exchange:local .
docker build -f web/Dockerfile -t esm-web:local .
```

## 约定

- 价格与金额：内部整数分；JSON 里是两位小数的字符串（`"102.52"`）。时间：Unix 毫秒。交易日：Asia/Shanghai。
- 行情、做市、异动、社区、流动性、后台只依赖 `pkg/types` 和 `pkg/ports`，不引用别的模块的 `internal`。`internal/app` 和 `cmd/exchange` 负责把实现装到一起。时间一律走 `ports.Clock`，不直接调 `time.Now()`。
- 结算只发布 B 与 RP；交易所不接受其他改价手段。做市模块拿不到比赛数据。
- 每个模块只改自己的目录。`contracts/`、`config/`、`exchange/pkg/`、`exchange/go.mod`、`exchange/cmd/` 的改动先提给协调者。
- 数据来源：历史数据来自 Leaguepedia（CC BY-SA 3.0），展示处须注明出处。回填的模型 K 线必须标注“模拟数据”。
- 进行中对局（停牌信号）：`settlement/esm_settlement/live.py`，配置 `config/live_match.json`；`python3 -m esm_settlement live-status`。默认 LoL Esports `getLive`（无需 CI secret）；PandaScore 为可选备用。说明见 `settlement/esm_settlement/sources.md`。
