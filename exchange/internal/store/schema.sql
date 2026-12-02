-- 交易所数据库（文档 8.5）。开发档用 SQLite，语句保持可移植，生产档换 PostgreSQL。
-- 金额一律整数分（*_cents），时间一律 Unix 毫秒（*_ms / ts_ms）。
-- 表的归属模块写在注释里；模块只能写自己的表，读别人的表走 ports 接口。
-- 比赛与结算明细不在这里：它们属于结算服务（Python），见 data-api.yaml。

-- gateway / ledger ---------------------------------------------------------

CREATE TABLE IF NOT EXISTS accounts (            -- ledger
  id            TEXT PRIMARY KEY,                -- u_<n> | mm_<code> | reserve_<code> | issuer_<code> | sys_fee | sys_grant
  nickname      TEXT NOT NULL UNIQUE,
  kind          TEXT NOT NULL,                   -- user | mm | reserve | issuer | system
  status        TEXT NOT NULL DEFAULT 'active',  -- active | restricted | frozen
  cash_cents    INTEGER NOT NULL DEFAULT 0,
  frozen_cents  INTEGER NOT NULL DEFAULT 0,
  created_ms    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS auth_tokens (         -- gateway
  token       TEXT PRIMARY KEY,
  account_id  TEXT NOT NULL REFERENCES accounts(id),
  is_admin    INTEGER NOT NULL DEFAULT 0,
  created_ms  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS positions (           -- ledger
  account_id         TEXT NOT NULL REFERENCES accounts(id),
  symbol             TEXT NOT NULL,
  qty                INTEGER NOT NULL DEFAULT 0,
  frozen_qty         INTEGER NOT NULL DEFAULT 0,
  cost_cents         INTEGER NOT NULL DEFAULT 0,  -- 当前持仓总成本；avg_cost = cost_cents / qty
  realized_pnl_cents INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (account_id, symbol)
);

CREATE TABLE IF NOT EXISTS ledger_entries (      -- ledger；只增不改。同一 tx_id 的分录按 asset 求和为 0
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  tx_id          INTEGER NOT NULL,
  account_id     TEXT NOT NULL REFERENCES accounts(id),
  asset          TEXT NOT NULL,                   -- 'POINTS' 或标的代码
  amount         INTEGER NOT NULL,                -- 带符号；POINTS 为分，标的为股
  balance_after  INTEGER NOT NULL,
  ref_type       TEXT NOT NULL,                   -- trade | fee | grant | rebate | reserve_transfer | listing | delisting
  ref_id         TEXT NOT NULL,
  ts_ms          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ledger_entries_account ON ledger_entries(account_id, id);
CREATE INDEX IF NOT EXISTS ledger_entries_tx ON ledger_entries(tx_id);

CREATE TABLE IF NOT EXISTS equity_snapshots (    -- ledger；日终资产快照（资产曲线）
  account_id    TEXT NOT NULL,
  trading_day   TEXT NOT NULL,
  equity_cents  INTEGER NOT NULL,
  PRIMARY KEY (account_id, trading_day)
);

-- engine / session ---------------------------------------------------------

CREATE TABLE IF NOT EXISTS stocks (              -- session
  code           TEXT PRIMARY KEY,               -- 6 位，永不复用
  name           TEXT NOT NULL,
  game           TEXT NOT NULL,
  region         TEXT NOT NULL,
  team           TEXT NOT NULL,
  team_short     TEXT NOT NULL,
  position       TEXT NOT NULL,
  status         TEXT NOT NULL,                  -- inquiry | new | normal | st | delisted
  listed_on      TEXT NOT NULL,
  total_supply   INTEGER NOT NULL,
  float_shares   INTEGER NOT NULL,
  mm_inventory   INTEGER NOT NULL,
  ipo_price_cents INTEGER NOT NULL,
  grade          TEXT NOT NULL DEFAULT '',
  b              REAL NOT NULL,                  -- 当前价值中枢（展示用）
  rp_cents       INTEGER NOT NULL,               -- 当前盘段 RP
  rp_trading_day TEXT NOT NULL,
  rp_session     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS team_history (        -- session；战队变更留历史，不覆盖
  code      TEXT NOT NULL,
  team      TEXT NOT NULL,
  from_day  TEXT NOT NULL,
  to_day    TEXT,
  PRIMARY KEY (code, from_day)
);

CREATE TABLE IF NOT EXISTS reference_prices (    -- session；结算发布的每一条 B/RP，全部版本保留
  symbol          TEXT NOT NULL,
  trading_day     TEXT NOT NULL,
  session         TEXT NOT NULL,                 -- main | result
  version         INTEGER NOT NULL,
  b               REAL NOT NULL,
  rp_cents        INTEGER NOT NULL,
  source_kind     TEXT NOT NULL,                 -- settlement | daily_roll | listing | correction | resume_reprice
  match_id        TEXT NOT NULL DEFAULT '',
  params_version  TEXT NOT NULL,
  settlement_json TEXT NOT NULL DEFAULT '',      -- SettlementSummary
  published_ms    INTEGER NOT NULL,
  received_ms     INTEGER NOT NULL,
  PRIMARY KEY (symbol, trading_day, session, version)
);

CREATE TABLE IF NOT EXISTS session_closes (      -- session；每个盘段的收盘价（RP 公式里的 P）
  symbol       TEXT NOT NULL,
  trading_day  TEXT NOT NULL,
  session      TEXT NOT NULL,
  close_cents  INTEGER NOT NULL,
  had_trades   INTEGER NOT NULL,
  closed_ms    INTEGER NOT NULL,
  PRIMARY KEY (symbol, trading_day, session)
);

CREATE TABLE IF NOT EXISTS matches (             -- session；停牌调度用的赛程镜像
  id          TEXT PRIMARY KEY,
  json        TEXT NOT NULL,                     -- types.Match
  start_ms    INTEGER NOT NULL,
  status      TEXT NOT NULL,
  updated_ms  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS halt_events (         -- session
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  scope     TEXT NOT NULL,                       -- symbol | match | market
  symbol    TEXT NOT NULL DEFAULT '',
  match_id  TEXT NOT NULL DEFAULT '',
  reason    TEXT NOT NULL,
  detail    TEXT NOT NULL DEFAULT '',
  start_ms            INTEGER NOT NULL,
  end_ms              INTEGER NOT NULL DEFAULT 0,
  expected_resume_ms  INTEGER NOT NULL DEFAULT 0  -- 预计复牌时间，0 表示未知
);

CREATE TABLE IF NOT EXISTS orders (              -- engine（异步落库；订单簿真相在内存 + WAL）
  id             INTEGER PRIMARY KEY,
  cl_ord_id      TEXT NOT NULL,
  account_id     TEXT NOT NULL,
  symbol         TEXT NOT NULL,
  side           TEXT NOT NULL,
  type           TEXT NOT NULL,
  price_cents    INTEGER NOT NULL,
  qty            INTEGER NOT NULL,
  filled         INTEGER NOT NULL DEFAULT 0,
  filled_cents   INTEGER NOT NULL DEFAULT 0,
  fee_cents      INTEGER NOT NULL DEFAULT 0,
  status         TEXT NOT NULL,                  -- new | partially_filled | filled | canceled | rejected
  reject_code    TEXT NOT NULL DEFAULT '',
  reject_detail  TEXT NOT NULL DEFAULT '',
  cancel_reason  TEXT NOT NULL DEFAULT '',
  auto_relist    INTEGER NOT NULL DEFAULT 0,
  trading_day    TEXT NOT NULL,
  session        TEXT NOT NULL,
  created_ms     INTEGER NOT NULL,
  updated_ms     INTEGER NOT NULL,
  UNIQUE (account_id, cl_ord_id)
);
CREATE INDEX IF NOT EXISTS orders_account ON orders(account_id, id);
CREATE INDEX IF NOT EXISTS orders_symbol_open ON orders(symbol, status);

CREATE TABLE IF NOT EXISTS trades (              -- engine；不可修改的事实表
  id               INTEGER PRIMARY KEY,
  symbol           TEXT NOT NULL,
  price_cents      INTEGER NOT NULL,
  qty              INTEGER NOT NULL,
  taker_side       TEXT NOT NULL,
  kind             TEXT NOT NULL,                -- continuous | auction
  trading_day      TEXT NOT NULL,
  session          TEXT NOT NULL,
  buy_order_id     INTEGER NOT NULL,
  sell_order_id    INTEGER NOT NULL,
  buy_account_id   TEXT NOT NULL,
  sell_account_id  TEXT NOT NULL,
  buy_fee_cents    INTEGER NOT NULL,
  sell_fee_cents   INTEGER NOT NULL,
  ts_ms            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS trades_symbol ON trades(symbol, id);
CREATE INDEX IF NOT EXISTS trades_buy_account ON trades(buy_account_id, id);
CREATE INDEX IF NOT EXISTS trades_sell_account ON trades(sell_account_id, id);

-- marketdata ---------------------------------------------------------------

CREATE TABLE IF NOT EXISTS klines (              -- marketdata（生产档换 ClickHouse）
  symbol          TEXT NOT NULL,
  interval        TEXT NOT NULL,                 -- 1m | 5m | 15m | 1h | 1d
  time_ms         INTEGER NOT NULL,              -- 开盘时间
  open_cents      INTEGER NOT NULL,
  high_cents      INTEGER NOT NULL,
  low_cents       INTEGER NOT NULL,
  close_cents     INTEGER NOT NULL,
  volume          INTEGER NOT NULL,
  turnover_cents  INTEGER NOT NULL,
  simulated       INTEGER NOT NULL DEFAULT 0,    -- 1 = 回填的模型 K 线
  PRIMARY KEY (symbol, interval, time_ms)
);

-- mm -----------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS mm_quotes (           -- mm；报价快照，用于考核覆盖率与价差
  symbol     TEXT NOT NULL,
  ts_ms      INTEGER NOT NULL,
  bid_cents  INTEGER NOT NULL,
  ask_cents  INTEGER NOT NULL,
  bid_qty    INTEGER NOT NULL,
  ask_qty    INTEGER NOT NULL,
  inventory  INTEGER NOT NULL,
  mode       TEXT NOT NULL,                      -- two_sided | reduce_only | protect | off
  PRIMARY KEY (symbol, ts_ms)
);

-- alerts -------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS alerts (              -- alerts；facts 与 narrative 分开存
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  symbol            TEXT NOT NULL,
  kind              TEXT NOT NULL,
  trigger_ms        INTEGER NOT NULL,
  facts_json        TEXT NOT NULL,
  causes_json       TEXT NOT NULL,
  narrative         TEXT NOT NULL,
  narrative_source  TEXT NOT NULL,               -- template | model | fallback
  confidence        TEXT NOT NULL,
  reported          INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS alerts_symbol ON alerts(symbol, trigger_ms);

-- liquidity ----------------------------------------------------------------

CREATE TABLE IF NOT EXISTS liquidity_daily (     -- liquidity
  symbol         TEXT NOT NULL,
  trading_day    TEXT NOT NULL,
  turnover_rate  REAL NOT NULL,
  depth_2pct     INTEGER NOT NULL,
  spread_pct     REAL NOT NULL,
  trade_count    INTEGER NOT NULL,
  traders        INTEGER NOT NULL,
  order_accounts INTEGER NOT NULL,
  lq             REAL NOT NULL,
  act            REAL NOT NULL,
  grade          TEXT NOT NULL,
  PRIMARY KEY (symbol, trading_day)
);

-- social -------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS posts (               -- social
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  symbol      TEXT NOT NULL,
  account_id  TEXT NOT NULL,
  parent_id   INTEGER,
  content     TEXT NOT NULL,
  likes       INTEGER NOT NULL DEFAULT 0,
  status      TEXT NOT NULL DEFAULT 'visible',
  created_ms  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS posts_symbol ON posts(symbol, id);

CREATE TABLE IF NOT EXISTS post_likes (          -- social
  post_id     INTEGER NOT NULL,
  account_id  TEXT NOT NULL,
  created_ms  INTEGER NOT NULL,
  PRIMARY KEY (post_id, account_id)
);

CREATE TABLE IF NOT EXISTS follows (             -- social
  account_id  TEXT NOT NULL,
  symbol      TEXT NOT NULL,
  created_ms  INTEGER NOT NULL,
  PRIMARY KEY (account_id, symbol)
);

-- admin / risk -------------------------------------------------------------

CREATE TABLE IF NOT EXISTS restricted_accounts ( -- admin；利益冲突受限名单
  account_id  TEXT NOT NULL,
  symbol      TEXT NOT NULL,                     -- '*' = 全部标的
  reason      TEXT NOT NULL,
  created_ms  INTEGER NOT NULL,
  PRIMARY KEY (account_id, symbol)
);

CREATE TABLE IF NOT EXISTS audit_log (           -- admin；只增不删
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  actor     TEXT NOT NULL,
  action    TEXT NOT NULL,
  target    TEXT NOT NULL,
  detail    TEXT NOT NULL,
  ts_ms     INTEGER NOT NULL
);
