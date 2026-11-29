import { useEffect, useState } from "react";
import { Link, useParams } from "react-router-dom";
import { api } from "../api/client";
import type { Order } from "../api/types";
import { useAuth } from "../auth/AuthContext";
import { AlertsPanel } from "../components/AlertsPanel";
import { DepthBook } from "../components/DepthBook";
import { KlineChart } from "../components/KlineChart";
import { OrderTicket } from "../components/OrderTicket";
import { SettlementPanel } from "../components/SettlementPanel";
import { TradeTape } from "../components/TradeTape";
import { useMyActivity, useSymbolStream } from "../hooks/useMarket";
import { fmtCountdown, fmtInt, fmtMoney, fmtPct, fmtPrice, priceDirection } from "../lib/format";
import { HALT_LABEL, ORDER_STATUS_LABEL, PHASE_LABEL, POSITION_LABEL, SESSION_LABEL, SIDE_LABEL, STATUS_LABEL } from "../lib/labels";

const WS_LABEL = { idle: "行情未连接", connecting: "行情连接中", open: "行情实时", reconnecting: "行情重连中" };

export function SymbolPage() {
  const { code = "" } = useParams();
  const { view: account, refresh } = useAuth();
  const { view, depth, trades, error, wsStatus } = useSymbolStream(code);
  const { orders } = useMyActivity(account !== null, () => void refresh());
  const [tab, setTab] = useState<"settle" | "alerts" | "talk">("settle");
  const [pick, setPick] = useState<string | null>(null);
  const [now, setNow] = useState(Date.now());
  const [notice, setNotice] = useState<string | null>(null);

  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, []);

  if (error) {
    return (
      <div className="page">
        <p className="error-line">{error}</p>
        <Link to="/">返回标的列表</Link>
      </div>
    );
  }
  if (!view) return <div className="page"><p className="empty">行情加载中…</p></div>;

  const { stock, state, ticker } = view;
  const dir = priceDirection(ticker.last, state.rp);
  const openOrders = (orders ?? []).filter((order) => order.symbol === code && (order.status === "new" || order.status === "partially_filled"));
  const remain = state.phase_ends_at > now ? fmtCountdown(state.phase_ends_at - now) : "";
  const settlement = view.last_settlement;

  return (
    <div className="page symbol-page">
      {state.phase === "halted" && (
        <div className="halt-banner" role="status">
          <b>{HALT_LABEL[state.halt_reason || ""]}</b>
          <span>{state.halt_detail}</span>
          <span>{state.resume_at > 0 ? `预计 ${fmtCountdown(state.resume_at - now)} 后复牌（${new Date(state.resume_at).toLocaleString("zh-CN", { timeZone: "Asia/Shanghai", hour12: false })}）` : "复牌时间待定"}</span>
        </div>
      )}
      {state.low_info && <div className="info-banner">本场预期胜率悬殊，结算贡献有限</div>}

      <header className="quote">
        <div className="quote-id">
          <span className="mono-mark" aria-hidden>{stock.name.slice(0, 1)}</span>
          <div>
            <h1>{stock.name} <small>{stock.code}</small></h1>
            <p>{stock.team_short} · {stock.team} · {POSITION_LABEL[stock.position]} · {stock.region}
              <span className="tag">{STATUS_LABEL[stock.status]}</span>
              {stock.grade && <span className="tag">流动性 {stock.grade}</span>}
            </p>
          </div>
        </div>
        <div className={`quote-last dir-${dir}`}>
          <strong>{fmtPrice(ticker.last)}</strong>
          <em>{fmtPct(ticker.change_pct)}</em>
          <small>相对参考价 {state.rp}</small>
        </div>
        <dl className="quote-stats">
          <div><dt>开盘</dt><dd>{fmtPrice(ticker.open)}</dd></div>
          <div><dt>最高</dt><dd className="dir-up">{fmtPrice(ticker.high)}</dd></div>
          <div><dt>最低</dt><dd className="dir-down">{fmtPrice(ticker.low)}</dd></div>
          <div><dt>成交量</dt><dd>{fmtInt(ticker.volume)}</dd></div>
          <div><dt>成交额</dt><dd>{fmtMoney(ticker.turnover)}</dd></div>
          <div><dt>价值中枢 B</dt><dd>{state.b.toFixed(2)}</dd></div>
        </dl>
        <div className="quote-phase">
          <span className={`phase phase-${state.phase}`}>{SESSION_LABEL[state.session]} · {PHASE_LABEL[state.phase]}</span>
          {remain && <span className="muted">{state.phase === "halted" ? "" : `本段剩余 ${remain}`}</span>}
          <span className={`ws ws-${wsStatus}`}>{WS_LABEL[wsStatus]}</span>
        </div>
      </header>

      {settlement && (
        <p className="settle-strip">
          最近结算　对 {settlement.opponent} {settlement.score}　预期系列赛胜率 {fmtPct(settlement.p_series * 100, 1, false)}　DPS {settlement.dps.toFixed(3)}　B {settlement.b_before.toFixed(2)} → {settlement.b_after.toFixed(2)}
          <button className="text-btn" onClick={() => setTab("settle")}>查看计算过程</button>
        </p>
      )}

      <div className="symbol-grid">
        <KlineChart code={code} state={state} />
        <OrderTicket
          view={view}
          depth={depth}
          account={account}
          pricePick={pick}
          onDone={(order) => {
            setNotice(orderText(order));
            void refresh();
          }}
        />
        <DepthBook depth={depth} rp={state.rp} last={ticker.last} onPick={setPick} />
        <TradeTape trades={trades} />
      </div>

      {notice && <p className="form-msg ok">{notice}</p>}

      {account && (
        <section className="panel">
          <header className="panel-head"><h2>我的未完成委托</h2></header>
          {openOrders.length === 0 ? <p className="empty">没有未完成的委托</p> : (
            <div className="table-wrap">
              <table>
                <thead><tr><th>方向</th><th>类型</th><th>价格</th><th>数量</th><th>已成</th><th>状态</th><th></th></tr></thead>
                <tbody>
                  {openOrders.map((order) => (
                    <tr key={order.id}>
                      <td className={order.side === "buy" ? "dir-up" : "dir-down"}>{SIDE_LABEL[order.side]}</td>
                      <td>{order.type === "limit" ? "限价" : "市价"}</td>
                      <td className="num">{order.price}</td>
                      <td className="num">{order.qty}</td>
                      <td className="num">{order.filled}</td>
                      <td>{ORDER_STATUS_LABEL[order.status]}</td>
                      <td><button className="text-btn" onClick={() => api.cancelOrder(order.id).then(() => refresh())}>撤单</button></td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      )}

      <section className="panel">
        <div className="seg" role="tablist">
          <button role="tab" className={tab === "settle" ? "on" : ""} onClick={() => setTab("settle")}>结算披露</button>
          <button role="tab" className={tab === "alerts" ? "on" : ""} onClick={() => setTab("alerts")}>异动</button>
          <button role="tab" className={tab === "talk" ? "on" : ""} onClick={() => setTab("talk")}>讨论</button>
        </div>
        {tab === "settle" && <SettlementPanel code={code} />}
        {tab === "alerts" && <AlertsPanel code={code} />}
        {tab === "talk" && <p className="empty">讨论区按标的分组。社区接口尚未接入，这里不会显示编造的发言。</p>}
      </section>
    </div>
  );
}

function orderText(order: Order): string {
  if (order.status === "filled") return `委托 ${order.id} 已全部成交，均价 ${(Number(order.filled_amount) / order.filled).toFixed(2)}`;
  if (order.status === "partially_filled") return `委托 ${order.id} 部分成交 ${order.filled} 股，其余挂在盘口`;
  if (order.status === "rejected") return order.reject_detail || "委托被拒绝";
  return `委托 ${order.id} 已挂出`;
}
