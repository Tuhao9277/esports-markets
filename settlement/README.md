# settlement（Python）

数据采集、校验、结算与 B / RP 发布。公式在 `esm_settlement/formulas.py`，参数在 `/config/params.vN.json`。

```bash
cd settlement
export ESM_DATA_DIR=../data          # 默认是 code/ 的兄目录 data/
export ESM_CONFIG_DIR=../config
export ESM_INTERNAL_TOKEN=dev

python3 -m unittest discover -s tests -v

python3 -m esm_settlement fetch      # Leaguepedia → data/bin/raw/
python3 -m esm_settlement clean      # raw → data/bin/clean/
python3 -m esm_settlement backfill   # 回放 → settlements / value_days / listing.json
python3 -m esm_settlement fake-exchange &   # 交易所未就绪时的假实现 :8080
python3 -m esm_settlement list       # POST 上市 B/RP
python3 -m esm_settlement serve      # data-api :8090
python3 -m esm_settlement daily --day YYYY-MM-DD   # 延迟结算 + 日滚 RP
```

对外契约：`/contracts/internal-api.yaml`（写交易所）、`/contracts/data-api.yaml`（供前端读）、`/contracts/schemas/*.json`。

数据落盘与来源说明：`data/bin/SOURCES.md`、`data/bin/raw/leaguepedia/manifest.json`。
