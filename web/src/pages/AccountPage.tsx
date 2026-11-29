import { useEffect, useState } from "react";
import { Link, Navigate } from "react-router-dom";
import { api } from "../api/client";
import type { EquityPoint, LedgerEntry, PositionView } from "../api/types";
import { useAuth } from "../auth/AuthContext";
import { useMyActivity } from "../hooks/useMarket";
import { fmtDateTime, fmtInt, fmtMoney, fmtPct, fmtSignedMoney, fmtTime } from "../lib/format";
import { ORDER_STATUS_LABEL, ORDER_TYPE_LABEL, REF_LABEL, SIDE_LABEL } from "../lib/labels";
import { fromCents } from "../lib/money";

export function AccountPage() {
  const { view, ready, refresh } = useAuth();
  const { orders, fills } = useMyActivity(view !== null, () => void refresh());
  const [positions, setPositions] = useState<PositionView[] | null>(null);
  const [ledger, setLedger] = useState<LedgerEntry[] | null>(null);
  const [curve, setCurve] = useState<EquityPoint[] | null>(null);
  const [tab, setTab] = useState<"orders" | "fills" | "ledger">("orders");

  useEffect(() => {
    if (!view) return;
    api.positions().then(setPositions);
    api.ledger(100).then(setLedger);
    api.equityCurve().then(setCurve);
  }, [view]);

  if (ready && !view) return <Navigate to="/login" replace />;
  if (!view) return <div className="page"><p className="empty">加载中…</p></div>;

  const { account } = view;
  return (
    <div className="page">
      <header className="page-head">
        <h1>{account.nickname} 的账户</h1>
        <p>浮动盈亏按最新成交价计算。积分不可充值、不可提现。</p>
      </header>
      <section className="stats">
        <div><span>总资产</span><b>{fmtMoney(view.equity)}</b></div>
        <div><span>可用</span><b>{fmtMoney(view.available)}</b></div>
        <div><span>冻结</span><b>{fmtMoney(account.frozen)}</b></div>
        <div><span>持仓市值</span><b>{fmtMoney(view.market_value)}</b></div>
        <div><span>已实现盈亏</span><b className={signClass(view.realized_pnl)}>{fmtSignedMoney(view.realized_pnl)}</b></div>
      </section>

      <section className="panel">
        <header className="panel-head"><h2>持仓</h2></header>
        {!positions || positions.length === 0 ? <p className="empty">还没有持仓。<Link to="/s/100001">去看看 BIN</Link></p> : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr><th>标的</th><th>数量</th><th>冻结</th><th>成本</th><th>最新</th><th>市值</th><th>浮动盈亏</th><th>已实现</th><th>集中度</th></tr>
              </thead>
              <tbody>
                {positions.map((pos) => (
                  <tr key={pos.symbol}>
                    <td><Link to={`/s/${pos.symbol}`}>{pos.name}</Link> <small className="muted">{pos.symbol}</small></td>
                    <td className="num">{fmtInt(pos.qty)}</td>
                    <td className="num">{fmtInt(pos.frozen)}</td>
                    <td className="num">{pos.avg_cost}</td>
                    <td className="num">{pos.last}</td>
                    <td className="num">{fmtMoney(pos.market_value)}</td>
                    <td className={`num ${signClass(pos.unrealized_pnl)}`}>{fmtSignedMoney(pos.unrealized_pnl)}</td>
                    <td className={`num ${signClass(pos.realized_pnl)}`}>{fmtSignedMoney(pos.realized_pnl)}</td>
                    <td className="num">{fmtPct(pos.concentration_pct)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {curve && curve.length > 0 && (
          <p className="chart-note">资产按日终快照记录，目前 {curve.length} 个交易日：{curve.map((point) => `${point.trading_day} ${fmtMoney(point.equity)}`).join("，")}</p>
        )}
      </section>

      <section className="panel">
        <div className="seg">
          <button className={tab === "orders" ? "on" : ""} onClick={() => setTab("orders")}>委托</button>
          <button className={tab === "fills" ? "on" : ""} onClick={() => setTab("fills")}>成交</button>
          <button className={tab === "ledger" ? "on" : ""} onClick={() => setTab("ledger")}>流水</button>
        </div>
        {tab === "orders" && (
          <div className="table-wrap">
            <table>
              <thead><tr><th>时间</th><th>标的</th><th>方向</th><th>类型</th><th>价格</th><th>数量</th><th>已成</th><th>状态</th><th></th></tr></thead>
              <tbody>
                {(orders ?? []).map((order) => (
                  <tr key={order.id}>
                    <td>{fmtTime(order.created_at)}</td>
                    <td><Link to={`/s/${order.symbol}`}>{order.symbol}</Link></td>
                    <td className={order.side === "buy" ? "dir-up" : "dir-down"}>{SIDE_LABEL[order.side]}</td>
                    <td>{ORDER_TYPE_LABEL[order.type]}</td>
                    <td className="num">{order.price}</td>
                    <td className="num">{order.qty}</td>
                    <td className="num">{order.filled}</td>
                    <td>{ORDER_STATUS_LABEL[order.status]}{order.reject_detail ? `：${order.reject_detail}` : ""}</td>
                    <td>{(order.status === "new" || order.status === "partially_filled") && <button className="text-btn" onClick={() => api.cancelOrder(order.id)}>撤单</button>}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {orders?.length === 0 && <p className="empty">没有委托</p>}
          </div>
        )}
        {tab === "fills" && (
          <div className="table-wrap">
            <table>
              <thead><tr><th>时间</th><th>标的</th><th>方向</th><th>价格</th><th>数量</th><th>手续费</th><th>角色</th></tr></thead>
              <tbody>
                {(fills ?? []).map((fill) => (
                  <tr key={`${fill.trade_id}-${fill.order_id}`}>
                    <td>{fmtTime(fill.ts)}</td>
                    <td>{fill.symbol}</td>
                    <td className={fill.side === "buy" ? "dir-up" : "dir-down"}>{SIDE_LABEL[fill.side]}</td>
                    <td className="num">{fill.price}</td>
                    <td className="num">{fill.qty}</td>
                    <td className="num">{fill.fee}</td>
                    <td>{fill.liquidity === "maker" ? "挂单" : fill.liquidity === "taker" ? "吃单" : "集合竞价"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {fills?.length === 0 && <p className="empty">没有成交</p>}
          </div>
        )}
        {tab === "ledger" && (
          <div className="table-wrap">
            <table>
              <thead><tr><th>时间</th><th>资产</th><th>变动</th><th>余额</th><th>类型</th></tr></thead>
              <tbody>
                {(ledger ?? []).map((entry) => (
                  <tr key={entry.id}>
                    <td>{fmtDateTime(entry.ts)}</td>
                    <td>{entry.asset === "POINTS" ? "积分" : entry.asset}</td>
                    <td className="num">{entry.asset === "POINTS" ? fmtSignedMoney(fromCents(entry.amount)) : fmtInt(entry.amount)}</td>
                    <td className="num">{entry.asset === "POINTS" ? fmtMoney(fromCents(entry.balance_after)) : fmtInt(entry.balance_after)}</td>
                    <td>{REF_LABEL[entry.ref_type] ?? entry.ref_type}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}

function signClass(money: string): string {
  if (money.startsWith("-")) return "dir-down";
  if (money === "0.00") return "dir-flat";
  return "dir-up";
}
