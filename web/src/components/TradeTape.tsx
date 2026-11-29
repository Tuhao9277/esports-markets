import type { Trade } from "../api/types";
import { fmtInt, fmtTime } from "../lib/format";

export function TradeTape({ trades }: { trades: Trade[] }) {
  return (
    <section className="panel tape-panel">
      <header className="panel-head">
        <h2>逐笔成交</h2>
        <span className="muted">{trades.length} 笔</span>
      </header>
      <div className="depth-head">
        <span>时间</span>
        <span>价格</span>
        <span>数量</span>
      </div>
      <div className="tape">
        {trades.length === 0 && <p className="empty">暂无成交</p>}
        {trades.map((trade) => (
          <div key={trade.id} className="tape-row">
            <span className="muted">{fmtTime(trade.ts)}</span>
            <span className={`num dir-${trade.taker_side === "buy" ? "up" : "down"}`}>{trade.price}</span>
            <span className="num">
              {fmtInt(trade.qty)}
              <i className="taker">{trade.taker_side === "buy" ? "买" : "卖"}</i>
            </span>
          </div>
        ))}
      </div>
    </section>
  );
}
