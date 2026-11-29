# contracts：接口与数据契约（唯一事实来源）

| 文件 | 内容 | 实现方 → 使用方 |
|---|---|---|
| `openapi.yaml` | 对外 REST | gateway、marketdata、alerts、social、liquidity、admin → web |
| `ws.md` | WebSocket 频道与信封 | marketdata → web |
| `internal-api.yaml` | 结算写交易所（上市、赛程、B/RP、数据侧停牌） | gateway/session → settlement |
| `data-api.yaml` | 比赛、选手数据、结算披露（只读） | settlement → web（经网关代理） |
| `schemas/*.schema.json` | 结算记录、清洗后数据、历史回填、FactCard | settlement、alerts |
| `db/schema.sql` | 交易所表结构与表的归属模块 | 各 Go 模块 |
| `fixtures/*.json` | 每类报文一个样例（文档算例值，非真实数据） | 联调与 mock |

代码侧镜像：Go `exchange/pkg/types`（类型）与 `exchange/pkg/ports`（模块间接口）；TypeScript `web/src/api/types.ts`；
Python `settlement/esm_settlement/formulas.py`（公式）。参数与规则在 `/config`。

改契约的规矩：契约由核心链路负责人维护。需要新增或改字段时，先向协调者提出，改 `contracts/` 与三处镜像，
再改实现；只加字段、不改已有字段的含义。
