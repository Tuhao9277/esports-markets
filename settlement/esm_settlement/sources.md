# 数据来源说明（data/bin）

## Leaguepedia（L2 历史回填）

| 项 | 内容 |
|---|---|
| 端点 | `https://lol.fandom.com/api.php?action=cargoquery` |
| 许可 | CC BY-SA 3.0，展示处须注明 “Leaguepedia” |
| 原始落盘 | `data/bin/raw/leaguepedia/<dataset>/<partition>.json.gz` |
| 清单 | `data/bin/raw/leaguepedia/manifest.json`（每文件行数、sha256、抓取时间、字段说明） |
| 清洗结果 | `data/bin/clean/`（CSV / JSON，列名对齐 `contracts/schemas`） |

### 抓到的表与用途

| 数据集 | 表 | 用途 |
|---|---|---|
| tournaments | Tournaments | 赛事等级（配合 `config/event_tiers.json`） |
| team_renames | TeamRenames | Elo 里同队改名共用一个评级 |
| players | Players | 已上市选手档案 |
| player_games | ScoreboardPlayers（仅 BIN） | 上市选手逐局统计 |
| player_games_games | ScoreboardGames（经 BIN 关联） | 与上表配套的比赛行 |
| scoreboard_games | ScoreboardGames（Primary/Showmatch，自 2019） | 全队 Elo、积分榜重算 |
| match_schedule | MatchSchedule（同上） | 赛制 BestOf、计划开赛时间、弃权 |
| scoreboard_players | ScoreboardPlayers（Primary/Showmatch，自 2024） | 位置 z 分数分布、对位评分 |

### 字段含义（清洗后）

见各 schema：`player_game_stats`、`match`、`value_day`、`settlement`。派生字段：

- `kda = (K+A)/max(D,1)`
- `kp = (K+A)/team_kills`（队伍击杀为 0 时为 null）
- `dpm/gpm/vspm = 对应原值 / duration_min`
- `csd15` 恒为 null（源没有 15 分钟对位差）

### 没有的数据

- 实时赛果（L1）：Leaguepedia 没有；进行中对局见下方 live 模块
- CSD@15 / 15 分钟经济差
- 官方积分榜历史快照（用赛果逐日重算代替）
- 广播记分板核对（文档 8.6 的 L3 校验，记为 skipped）

## 进行中对局（live halt 信号）

| 项 | 内容 |
|---|---|
| 代码 | `esm_settlement/live.py` |
| 配置 | `config/live_match.json`；选手映射在 `config/symbols.json` → `source_ids` |
| 默认主源 | LoL Esports persisted API（`getLive`），无需 CI secret |
| 备用 | PandaScore `GET /lol/matches/running`（需 `PANDASCORE_TOKEN`，缺省则跳过） |
| 测试 | `MockLiveProvider` + `tests/test_live.py`（不碰网络） |
| CLI | `python3 -m esm_settlement live-status [--provider lolesports\|pandascore\|mock]` |
| 接入点 | 轮询结果经 `to_exchange_match` → `PUT /internal/v1/matches/{id}`（`live` / `finished`） |

对比、ToS、延迟与商用路径见 Project store 文档 `docs/live-match-data-sources.md`。
