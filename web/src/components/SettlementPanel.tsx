import { useEffect, useState } from "react";
import { api } from "../api/client";
import type { SettlementRecord } from "../api/types";
import { fmtNum, fmtPct } from "../lib/format";
import { TIER_LABEL } from "../lib/labels";

export function SettlementPanel({ code }: { code: string }) {
  const [list, setList] = useState<SettlementRecord[] | null>(null);
  const [detail, setDetail] = useState<SettlementRecord | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let alive = true;
    api
      .settlements(code)
      .then(async (items) => {
        if (!alive) return;
        setList(items);
        if (items[0]) setDetail(await api.settlement(items[0].match_id, code));
      })
      .catch((err: unknown) => {
        if (alive) setError(err instanceof Error ? err.message : "结算数据加载失败");
      });
    return () => {
      alive = false;
    };
  }, [code]);

  if (error) return <p className="error-line">{error}</p>;
  if (!list) return <p className="empty">结算加载中…</p>;
  if (!detail) return <p className="empty">还没有已发布的结算</p>;

  const exp = detail.expectation;
  return (
    <div className="settle">
      <p className="chart-note">
        以下为可逐步复算的结算披露。当前数字来自契约样例（需求文档 3.9 的演示算例），不是 BIN 的真实赛果，也不是真实价格。
        正式数据来自 Leaguepedia，按 CC BY-SA 3.0 注明出处。
      </p>
      <div className="settle-head">
        <div>
          <b>{detail.team ?? detail.player_code}</b> {detail.score} {detail.opponent}
          <span className="muted"> · {detail.league} {TIER_LABEL[detail.tier] ?? detail.tier} {detail.format}</span>
        </div>
        <span className="tag">{detail.status === "PUBLISHED" ? "已发布" : detail.status}</span>
      </div>
      <ol className="steps">
        <li>
          <b>赛前预期</b>
          <span>队伍 Elo {fmtNum(exp.elo_team, 0)} 对 {fmtNum(exp.elo_opp, 0)}，单局胜率 {fmtPct((exp.p_game ?? 0) * 100, 1, false)}，系列赛胜率 {fmtPct((exp.p_series ?? 0) * 100, 1, false)}，信息含量 {fmtNum(exp.icf, 3)}</span>
        </li>
        <li>
          <b>逐局</b>
          <div className="table-wrap">
            <table>
              <thead>
                <tr><th>局</th><th>结果</th><th>K/D/A</th><th>KDA</th><th>参团</th><th>分均伤害</th><th>分均经济</th><th>R</th><th>T</th><th>MPS</th></tr>
              </thead>
              <tbody>
                {detail.games.map((game) => (
                  <tr key={game.game_no}>
                    <td>{game.game_no}{game.decider ? " 决胜" : ""}</td>
                    <td className={game.result === "win" ? "dir-up" : "dir-down"}>{game.result === "win" ? "胜" : "负"}</td>
                    <td>{game.stats.kills}/{game.stats.deaths}/{game.stats.assists}</td>
                    <td>{fmtNum(game.stats.kda, 1)}</td>
                    <td>{game.stats.kp === null ? "--" : fmtPct(game.stats.kp * 100, 0)}</td>
                    <td>{game.stats.dpm ?? "--"}</td>
                    <td>{game.stats.gpm ?? "--"}</td>
                    <td>{fmtNum(game.R, 3)}</td>
                    <td>{fmtNum(game.T, 3)}</td>
                    <td>{fmtNum(game.mps, 2)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {detail.games.some((game) => game.missing && game.missing.length > 0) && (
            <span className="muted">z 分数：{detail.games[0].missing?.join("；")}</span>
          )}
        </li>
        <li>
          <b>汇总</b>
          <span>系列赛分 S {fmtNum(detail.S, 3)} → 原始日度分 {fmtNum(detail.dps_raw, 3)} → 按有效局数 {fmtNum(detail.n_eff, 1)} 收缩后 DPS {fmtNum(detail.dps, 3)}</span>
        </li>
        <li>
          <b>价值中枢</b>
          <span>增长率 g {fmtNum(detail.g, 3)}，B {fmtNum(detail.b_before, 2)} → {fmtNum(detail.b_after, 2)}，下一盘段参考价 {detail.rp_next?.toFixed(2) ?? "--"}</span>
        </li>
      </ol>
    </div>
  );
}
