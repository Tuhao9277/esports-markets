import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { api } from "../api/client";
import type { SettlementRecord } from "../api/types";
import { fmtPct } from "../lib/format";
import { TIER_LABEL } from "../lib/labels";

export function MatchesPage() {
  const [items, setItems] = useState<SettlementRecord[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    api.settlements("100001").then(setItems).catch((err: unknown) => setError(err instanceof Error ? err.message : "加载失败"));
  }, []);

  return (
    <div className="page">
      <header className="page-head">
        <h1>赛事</h1>
        <p>赛果与行情页用同一份结算数据。赛程接口尚未接入时，这里只列出已发布的结算。</p>
      </header>
      {error && <p className="error-line">{error}</p>}
      <div className="cards">
        {items?.map((item) => (
          <article key={item.match_id} className="card">
            <div className="card-top">
              <div>
                <b>{item.team ?? "BIN"} {item.score} {item.opponent}</b>
                <small>{item.league} · {TIER_LABEL[item.tier] ?? item.tier} · {item.format} · {item.trading_day}</small>
              </div>
              <span className="tag">{item.status === "PUBLISHED" ? "已发布" : item.status}</span>
            </div>
            <dl>
              <div><dt>预期系列赛胜率</dt><dd>{fmtPct((item.expectation.p_series ?? 0) * 100, 1, false)}</dd></div>
              <div><dt>DPS</dt><dd>{item.dps.toFixed(3)}</dd></div>
              <div><dt>B</dt><dd>{item.b_before.toFixed(2)} → {item.b_after.toFixed(2)}</dd></div>
            </dl>
            <Link to="/s/100001">在行情页查看计算过程</Link>
          </article>
        ))}
      </div>
      {items?.length === 0 && <p className="empty">还没有已发布的结算</p>}
    </div>
  );
}

export function BoardsPage() {
  const boards = ["涨幅", "跌幅", "成交额", "人气", "流动性", "已实现盈亏"];
  return (
    <div className="page">
      <header className="page-head">
        <h1>榜单</h1>
        <p>已实现盈亏榜只按已经落袋的盈亏排序，浮动盈亏不计入。</p>
      </header>
      <div className="cards">
        {boards.map((name) => (
          <article key={name} className="card">
            <b>{name}</b>
            <p className="empty">榜单接口尚未接入，不展示占位名次。</p>
          </article>
        ))}
      </div>
    </div>
  );
}

export function AdminPage() {
  return (
    <div className="page">
      <header className="page-head">
        <h1>后台</h1>
        <p>停牌、参数版本、账户限制和审计日志由后台模块提供，不在第一个里程碑里。这里不提供会改动真实状态的按钮。</p>
      </header>
    </div>
  );
}
