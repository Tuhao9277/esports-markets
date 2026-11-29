import { useEffect, useState } from "react";
import { ApiFailure, api } from "../api/client";
import type { AccountView, DepthSnapshot, Money, Order, OrderType, Side, SymbolView } from "../api/types";
import { fmtMoney, fmtPct, fmtPrice } from "../lib/format";
import { newClOrdId, REJECT_LABEL } from "../lib/labels";
import { parseCents } from "../lib/money";

export function OrderTicket({
  view,
  depth,
  account,
  pricePick,
  onDone,
}: {
  view: SymbolView;
  depth: DepthSnapshot | null;
  account: AccountView | null;
  pricePick: Money | null;
  onDone: (order: Order) => void;
}) {
  const { stock, state } = view;
  const [side, setSide] = useState<Side>("buy");
  const [type, setType] = useState<OrderType>("limit");
  const [price, setPrice] = useState(state.last);
  const [qty, setQty] = useState("10");
  const [autoRelist, setAutoRelist] = useState(false);
  const [touched, setTouched] = useState(false);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<{ tone: "ok" | "bad"; text: string } | null>(null);
  const [preview, setPreview] = useState<string>("");

  useEffect(() => {
    if (pricePick) {
      setPrice(pricePick);
      setType("limit");
      setTouched(true);
    }
  }, [pricePick]);

  useEffect(() => {
    if (touched) return;
    const hint = side === "buy" ? depth?.asks[0]?.price : depth?.bids[0]?.price;
    if (hint) setPrice(hint);
  }, [side, depth, touched]);

  const qtyNum = Number(qty);
  const priceOk = type === "market" || parseCents(price) !== null;

  useEffect(() => {
    if (!account || !Number.isInteger(qtyNum) || qtyNum < 1 || !priceOk) {
      setPreview("");
      return;
    }
    let alive = true;
    const timer = setTimeout(() => {
      api
        .previewOrder({
          cl_ord_id: "preview",
          symbol: stock.code,
          side,
          type,
          qty: qtyNum,
          price: type === "limit" ? price : undefined,
        })
        .then((est) => {
          if (!alive) return;
          if (est.would_reject) {
            setPreview(est.reject_detail || REJECT_LABEL[est.would_reject]);
            return;
          }
          if (est.est_fill_qty === 0) {
            setPreview("按当前盘口不会立即成交，将挂单等待。");
            return;
          }
          const partial = est.est_fill_qty < qtyNum ? `，可成交 ${est.est_fill_qty} 股，其余挂出` : "";
          setPreview(
            `预估均价 ${fmtPrice(est.est_avg_price)}，滑点 ${fmtPct(est.est_slippage_pct, 2)}，手续费 ${fmtMoney(est.est_fee)}，穿过 ${est.levels_consumed} 档${partial}`,
          );
        })
        .catch(() => {
          if (alive) setPreview("");
        });
    }, 250);
    return () => {
      alive = false;
      clearTimeout(timer);
    };
  }, [account, stock.code, side, type, price, qtyNum, priceOk]);

  async function submit() {
    if (!account || busy) return;
    setBusy(true);
    setMessage(null);
    try {
      const order = await api.placeOrder({
        cl_ord_id: newClOrdId(),
        symbol: stock.code,
        side,
        type,
        qty: qtyNum,
        price: type === "limit" ? price : undefined,
        auto_relist: autoRelist,
      });
      if (order.status === "rejected") {
        setMessage({ tone: "bad", text: order.reject_detail || REJECT_LABEL[order.reject_code ?? "invalid_qty"] });
      } else {
        const done = order.status === "filled" ? "已全部成交" : order.status === "partially_filled" ? `已成交 ${order.filled} 股` : "已挂出";
        setMessage({ tone: "ok", text: `${side === "buy" ? "买入" : "卖出"}委托${done}` });
        onDone(order);
      }
    } catch (err) {
      setMessage({ tone: "bad", text: err instanceof ApiFailure ? err.message : "下单失败" });
    } finally {
      setBusy(false);
    }
  }

  const tradable = state.phase === "continuous" || state.phase === "auction";
  const canSubmit = !!account && tradable && Number.isInteger(qtyNum) && qtyNum >= 1 && qtyNum <= stock.max_order_qty && priceOk && !busy;

  return (
    <section className="panel ticket">
      <header className="panel-head">
        <h2>下单</h2>
        <span className="muted">T+0 · 最小 1 股</span>
      </header>
      <div className="side-switch">
        <button className={side === "buy" ? "buy on" : "buy"} onClick={() => setSide("buy")}>买入</button>
        <button className={side === "sell" ? "sell on" : "sell"} onClick={() => setSide("sell")}>卖出</button>
      </div>
      <div className="seg full">
        <button className={type === "limit" ? "on" : ""} onClick={() => setType("limit")}>限价</button>
        <button className={type === "market" ? "on" : ""} onClick={() => setType("market")}>市价</button>
      </div>
      <label className="field">
        <span>价格</span>
        <span className="stepper">
          <button onClick={() => nudge(-1)} disabled={type === "market"} aria-label="减一个价位">−</button>
          <input
            inputMode="decimal"
            value={type === "market" ? "对手价" : price}
            disabled={type === "market"}
            onChange={(event) => {
              setTouched(true);
              setPrice(event.target.value);
            }}
          />
          <button onClick={() => nudge(1)} disabled={type === "market"} aria-label="加一个价位">+</button>
        </span>
      </label>
      <p className="hint">价格笼子 {fmtPrice(state.limit_down)} – {fmtPrice(state.limit_up)}（参考价 {state.rp} ±{stock.limit_pct}%）</p>
      <label className="field">
        <span>数量（股）</span>
        <input inputMode="numeric" value={qty} onChange={(event) => setQty(event.target.value.replace(/[^\d]/g, ""))} />
      </label>
      <div className="qty-picks">
        {[10, 50, 100].map((n) => (
          <button key={n} onClick={() => setQty(String(n))}>{n}</button>
        ))}
      </div>
      <label className="check">
        <input type="checkbox" checked={autoRelist} onChange={(event) => setAutoRelist(event.target.checked)} />
        停牌撤单后，若价格仍在新笼子内则自动重挂
      </label>
      <p className={`preview ${preview.startsWith("预估") || preview.startsWith("按当前") ? "" : "bad"}`}>{preview}</p>
      {account ? (
        <button className={`submit ${side}`} disabled={!canSubmit} onClick={submit}>
          {busy ? "提交中…" : `${side === "buy" ? "买入" : "卖出"} ${stock.name}`}
        </button>
      ) : (
        <a className="submit buy linkish" href="/login">登录后下单</a>
      )}
      {!tradable && <p className="hint">当前{state.phase === "halted" ? "停牌" : "不在交易时段"}，委托会被拒绝。</p>}
      {message && <p className={`form-msg ${message.tone}`}>{message.text}</p>}
      <dl className="ticket-meta">
        <div><dt>可用积分</dt><dd>{account ? fmtMoney(account.available) : "--"}</dd></div>
        <div><dt>单笔上限</dt><dd>{stock.max_order_qty} 股</dd></div>
        <div><dt>持仓上限</dt><dd>{stock.position_cap} 股</dd></div>
        <div><dt>手续费</dt><dd>成交额 0.05%，最低 0.01</dd></div>
      </dl>
    </section>
  );

  function nudge(steps: number) {
    const cents = parseCents(price);
    if (cents === null) return;
    setTouched(true);
    setPrice((Math.max(1, cents + steps) / 100).toFixed(2));
  }
}
