# BIN 价格模拟与结算规则（用户确认，2026-11-29）

覆盖此前「上市基准日 2026-01-14=100」的默认做法。

## 1. 上市基准

- **上市日 = 选手出道日**（正式职业首秀日，以结算数据源记载为准）。
- 出道日收盘 / 基准价：**100**。

## 2. 历史走势模拟区间

- 从出道日到 **2026-11-29**（含）必须生成完整价格序列与可展示走势。
- 日常变动：仍按需求文档 / `formulas.py` 的价值日结算（B、RP 等）作为底盘。
- 事件冲击：在底盘之上叠加「含金量涨跌」模拟，使走势可读、可解释。

## 3. 上涨事件（含金量驱动）

按含金量分级给涨幅（具体百分比写入 `config/event_tiers.json` 或扩展配置，并在回报里列出最终表）：

| 级别 | 典型事件 | 涨幅方向 |
|------|----------|----------|
| S | 全球总决赛冠军、世界赛 FMVP | 大幅上涨 |
| A | MSI / 联赛季后赛冠军、重要国际赛冠军、赛区 FMVP | 明显上涨 |
| B | 常规赛高光、关键局高 KDA 带动胜利、入选赛事阵容等 | 温和上涨 |

同一事件不要重复计涨；多日发酵可把冲击摊到若干交易日。

## 4. 下跌事件（新闻 / 表现发酵）

下列情况应触发**明显下跌**（幅度写入配置，可分轻/中/重）：

- 对内矛盾、转会风波、公开骂战等负面新闻发酵
- 持续低 KDA、关键局崩盘
- 对位差距明显、因对位失利导致输掉比赛并形成舆情
- 其它需求文档或公开报道中的重大负面事件

负面事件需可追溯到来源（新闻链接或赛果+统计），不能凭空编造「新闻」；若暂时找不到一手报道，用赛果/对位/KDA 等客观数据触发「表现型」下跌，并在数据说明里标注「无独立新闻源」。

## 5. 结算数据来源

- 必须从相关站点获取（Leaguepedia Cargo 等已确认可用；其它站点按需求分析扩展）。
- 落盘：`data/bin/` 保留原始抓取、清洗结果、事件表（日期、类型、含金量等级、涨跌幅、来源 URL 或证据）。
- 产出：日出道日起至 2026-11-29 的 `value_day` / 价格序列，以及上市用的当前 B、RP。

## 6. 与前端 / 交易所

- 行情页展示模拟出的历史走势（K 线或折线），事件节点可做标注（可选，不阻塞里程碑）。
- 交易所上市 BIN 时使用该序列末端价格与 RP，做市围绕 RP 报价。

## 7. 已写入配置（2026-11-29）

- BIN 的 `listing_baseline` 为 **2019-02-25**。依据：`data/bin/clean/player_game_stats.csv` 首行，`LDL/2019 Season/Spring Season_Week 1_1_1`，UTC 2019-02-25 03:54:00，北京时间同日 11:54。`validation_report.json` 的 `listed_first_game_utc` 与此相同。这是次级联赛 LDL 的首秀，不是 LPL 首秀；按“以结算数据源记载的首场为准”采用这一天。
- 涨跌幅度在 `config/event_tiers.json` 的 `price_shocks`，与结算侧 `event_impacts.json` 一致。每条是日结之后对 B 的一次乘法冲击，同一 `event_id` 不重复，同一天合成绝对值不超过 45%。不再把一个档位的总幅度摊到多日。

| 键 | 幅度 | 含义 |
|---|---|---|
| S_worlds_champion | +35% | 全球总决赛冠军 |
| S_worlds_fmvp | +25% | 世界赛 FMVP |
| A_msi_champion | +20% | MSI 冠军 |
| A_first_stand_champion | +18% | First Stand 冠军 |
| A_lpl_playoffs_champion | +15% | LPL 季后赛/年终总决赛冠军 |
| A_finals_mvp | +12% | 决赛 MVP |
| B_regular_first | +6% | 常规赛第一 |
| B_cup_champion | +5% | 杯赛冠军 |
| B_allpro_first | +4% | LPL 一队 |
| B_highlight_series | +3% | 高光胜场 |
| B_allpro_second | +2% | LPL 二队 |
| N_worlds_runner_up | −12% | 全球总决赛亚军 |
| N_msi_runner_up | −10% | MSI 亚军 |
| N_performance_collapse_heavy | −8% | 关键局崩盘 |
| N_loss_streak_5 | −7% | 五连败 |
| N_playoffs_runner_up | −6% | 季后赛亚军 |
| N_performance_collapse_medium | −5% | 对位/表现拖累败北 |
| N_loss_streak_3 | −4% | 三连败 |
| N_performance_collapse_light | −3% | 低 KDA 败北 |

- 日结公式系数仍是 `config/params.v1.json`。`config/params.v2.json` 只登记本规则并指向冲击表，数字与 v1 相同。
- 结算已按出道日重算。`data/bin/settlement/listing.json` 的末端是 B≈191.80、RP 193.06（as_of 2026-11-29）。交易所上市用这个末端，不再用 140.43。
