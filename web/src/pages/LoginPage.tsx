import { useState, type FormEvent } from "react";
import { Link, Navigate, useNavigate } from "react-router-dom";
import { ApiFailure } from "../api/client";
import { useAuth } from "../auth/AuthContext";
import { fmtMoney } from "../lib/format";

export function LoginPage() {
  const { view, ready, register, login } = useAuth();
  const navigate = useNavigate();
  const [nickname, setNickname] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState<"register" | "login" | null>(null);

  if (ready && view) return <Navigate to="/s/100001" replace />;

  async function submit(event: FormEvent, mode: "register" | "login") {
    event.preventDefault();
    setBusy(mode);
    setError(null);
    try {
      const result = mode === "register" ? await register(nickname) : await login(nickname);
      if (mode === "register") {
        sessionStorage.setItem("esm_welcome", `已领取 ${fmtMoney(result.account.cash)} 积分。积分由平台赠予，不可充值、不可提现、不可转赠。`);
      }
      navigate("/s/100001");
    } catch (err) {
      setError(err instanceof ApiFailure ? err.message : "没有完成，请重试");
    } finally {
      setBusy(null);
    }
  }

  return (
    <main className="login">
      <Link to="/" className="brand">ESM</Link>
      <form className="login-card" onSubmit={(event) => submit(event, "register")}>
        <h1>进入模拟交易</h1>
        <p>用昵称注册或登录。注册即领取初始积分，开发阶段不做实名。</p>
        <label>
          昵称
          <input autoFocus value={nickname} maxLength={20} placeholder="2–20 个字符" onChange={(event) => setNickname(event.target.value)} />
        </label>
        {error && <p className="form-msg bad">{error}</p>}
        <button className="submit buy" type="submit" disabled={busy !== null || [...nickname.trim()].length < 2}>
          {busy === "register" ? "注册中…" : "注册并领取积分"}
        </button>
        <button className="submit ghost" type="button" disabled={busy !== null || nickname.trim().length === 0} onClick={(event) => submit(event, "login")}>
          {busy === "login" ? "登录中…" : "已有昵称，登录"}
        </button>
        <p className="hint">虚拟积分不可充值、不可提现、不可转赠，也不能兑换实物。</p>
      </form>
    </main>
  );
}
