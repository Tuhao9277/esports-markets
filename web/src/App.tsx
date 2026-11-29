import { useEffect, useState } from "react";
import { NavLink, Outlet, Route, Routes } from "react-router-dom";
import { getTransport } from "./api/transport";
import { useAuth } from "./auth/AuthContext";
import { fmtMoney } from "./lib/format";
import { AccountPage } from "./pages/AccountPage";
import { LoginPage } from "./pages/LoginPage";
import { MarketPage } from "./pages/MarketPage";
import { AdminPage, BoardsPage, MatchesPage } from "./pages/MorePages";
import { SymbolPage } from "./pages/SymbolPage";

export function App() {
  return (
    <Routes>
      <Route path="/login" element={<LoginPage />} />
      <Route element={<Shell />}>
        <Route index element={<MarketPage />} />
        <Route path="s/:code" element={<SymbolPage />} />
        <Route path="account" element={<AccountPage />} />
        <Route path="matches" element={<MatchesPage />} />
        <Route path="boards" element={<BoardsPage />} />
        <Route path="admin" element={<AdminPage />} />
      </Route>
    </Routes>
  );
}

function Shell() {
  const { view, logout } = useAuth();
  const mock = getTransport().mode === "mock";
  const control = getTransport().control;
  const [welcome, setWelcome] = useState<string | null>(null);

  useEffect(() => {
    const text = sessionStorage.getItem("esm_welcome");
    if (!text) return;
    sessionStorage.removeItem("esm_welcome");
    setWelcome(text);
  }, [view?.account.id]);

  return (
    <>
      <header className="nav">
        <NavLink to="/" className="brand">ESM <small>模拟交易</small></NavLink>
        <nav>
          <NavLink to="/" end>标的</NavLink>
          <NavLink to="/s/100001">BIN</NavLink>
          <NavLink to="/matches">赛事</NavLink>
          <NavLink to="/boards">榜单</NavLink>
          <NavLink to="/account">持仓</NavLink>
        </nav>
        <div className="nav-right">
          {mock && control && (
            <details className="mock-tools">
              <summary>Mock</summary>
              <button onClick={() => control.halt(5 * 60_000)}>停牌 5 分钟</button>
              <button onClick={() => control.resume()}>复牌</button>
              <button onClick={() => control.dropConnections()}>断开行情</button>
              <button onClick={() => { control.reset(); location.reload(); }}>清空账户</button>
            </details>
          )}
          {view ? (
            <>
              <NavLink to="/account" className="cash">{fmtMoney(view.available)} 积分</NavLink>
              <button className="text-btn" onClick={logout}>退出 {view.account.nickname}</button>
            </>
          ) : (
            <NavLink to="/login" className="login-link">登录</NavLink>
          )}
        </div>
      </header>
      {mock && (
        <div className="mock-banner">
          Mock 数据：行情、盘口、成交和结算来自需求文档 3.9 的演示算例，不是 BIN 的真实价格，也不是真实赛果。
        </div>
      )}
      {welcome && <div className="info-banner">{welcome}<button className="text-btn" onClick={() => setWelcome(null)}>知道了</button></div>}
      <Outlet />
      <footer className="foot">
        虚拟积分模拟交易，不可充值、不可提现、不可转赠。图表基于{" "}
        <a href="https://www.tradingview.com/" target="_blank" rel="noreferrer">TradingView</a> 开源库 lightweight-charts。
      </footer>
    </>
  );
}
