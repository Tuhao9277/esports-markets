import { useState } from "react";
import type { DepthSnapshot, Level, Money } from "../api/types";
import { fmtInt, fmtPrice, priceDirection } from "../lib/format";

function Rows({ levels, side, rp, max, onPick }: { levels: Level[]; side: "bid" | "ask"; rp: Money; max: number; onPick: (price: string) => void }) {
  return (
    <>
      {levels.map((level) => (
        <button key={`${side}-${level.price}`} className={`depth-row ${side}`} onClick={() => onPick(level.price)} title="填入委托价格">
          <span className="depth-bar" style={{ width: `${(level.qty / max) * 100}%` }} />
          <span className={`num dir-${priceDirection(level.price, rp)}`}>{level.price}</span>
          <span className="num">{fmtInt(level.qty)}</span>
          <span className="num muted">{level.orders}</span>
        </button>
      ))}
    </>
  );
}

export function DepthBook({ depth, rp, last, onPick }: { depth: DepthSnapshot | null; rp: Money; last: Money; onPick: (price: string) => void }) {
  const [levels, setLevels] = useState<5 | 10>(5);
  const bids = depth?.bids.slice(0, levels) ?? [];
  const asks = (depth?.asks.slice(0, levels) ?? []).slice().reverse();
  const max = Math.max(1, ...bids.map((l) => l.qty), ...asks.map((l) => l.qty));
  const spread = depth && depth.asks[0] && depth.bids[0] ? (Number(depth.asks[0].price) - Number(depth.bids[0].price)).toFixed(2) : "--";

  return (
    <section className="panel book-panel">
      <header className="panel-head">
        <h2>盘口</h2>
        <div className="seg">
          <button className={levels === 5 ? "on" : ""} onClick={() => setLevels(5)}>五档</button>
          <button className={levels === 10 ? "on" : ""} onClick={() => setLevels(10)}>十档</button>
        </div>
      </header>
      <div className="depth-head">
        <span>价格</span>
        <span>数量</span>
        <span>笔数</span>
      </div>
      <div className="depth">
        {asks.length === 0 && bids.length === 0 ? (
          <p className="empty">盘口为空</p>
        ) : (
          <>
            <Rows levels={asks} side="ask" rp={rp} max={max} onPick={onPick} />
            <div className="spread">
              价差 {spread} · 最新 <b className={`dir-${priceDirection(last, rp)}`}>{fmtPrice(last)}</b>
            </div>
            <Rows levels={bids} side="bid" rp={rp} max={max} onPick={onPick} />
          </>
        )}
      </div>
    </section>
  );
}
