import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { api } from "../api/client";
import type { SymbolView } from "../api/types";
import { fmtInt, fmtMoney, fmtPct, fmtPrice, priceDirection } from "../lib/format";
import { PHASE_LABEL, POSITION_LABEL, SESSION_LABEL } from "../lib/labels";

export function MarketPage() {
  const [items, setItems] = useState<SymbolView[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    api.symbols().then(setItems).catch((err: unknown) => setError(err instanceof Error ? err.message : "加载失败"));
  }, []);

  return (
    <div className="page">
      <header className="page-head">
        <h1>标的</h1>
        <p>第一个里程碑只上市 BIN。涨跌幅相对当前盘段的参考价。</p>
      </header>
      {error && <p className="error-line">{error}</p>}
      {!items && !error && <p className="empty">加载中…</p>}
      <div className="cards">
        {items?.map((item) => {
          const dir = priceDirection(item.ticker.last, item.state.rp);
          return (
            <Link key={item.stock.code} to={`/s/${item.stock.code}`} className="card">
              <div className="card-top">
                <span className="mono-mark">{item.stock.name.slice(0, 1)}</span>
                <div>
                  <b>{item.stock.name}</b>
                  <small>{item.stock.code} · {item.stock.team_short} · {POSITION_LABEL[item.stock.position]}</small>
                </div>
                <span className={`phase phase-${item.state.phase}`}>{SESSION_LABEL[item.state.session]} · {PHASE_LABEL[item.state.phase]}</span>
              </div>
              <div className={`card-price dir-${dir}`}>
                <strong>{fmtPrice(item.ticker.last)}</strong>
                <em>{fmtPct(item.ticker.change_pct)}</em>
              </div>
              <dl>
                <div><dt>参考价</dt><dd>{item.state.rp}</dd></div>
                <div><dt>成交额</dt><dd>{fmtMoney(item.ticker.turnover)}</dd></div>
                <div><dt>成交量</dt><dd>{fmtInt(item.ticker.volume)}</dd></div>
              </dl>
            </Link>
          );
        })}
      </div>
    </div>
  );
}
