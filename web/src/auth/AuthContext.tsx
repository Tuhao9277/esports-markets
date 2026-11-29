import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { api, getToken, setToken, setUnauthorizedHandler, type AuthResult } from "../api/client";
import { marketSocket } from "../api/ws";
import type { AccountView } from "../api/types";

interface AuthValue {
  view: AccountView | null;
  ready: boolean;
  register: (nickname: string) => Promise<AuthResult>;
  login: (nickname: string) => Promise<AuthResult>;
  logout: () => void;
  refresh: () => Promise<void>;
}

const AuthContext = createContext<AuthValue | null>(null);

export function AuthProvider({ children }: { children: ReactNode }) {
  const [view, setView] = useState<AccountView | null>(null);
  const [ready, setReady] = useState(false);

  const refresh = useCallback(async () => {
    if (!getToken()) {
      setView(null);
      return;
    }
    setView(await api.account());
  }, []);

  useEffect(() => {
    setUnauthorizedHandler(() => {
      setToken(null);
      setView(null);
      marketSocket.setToken(null);
    });
    const token = getToken();
    marketSocket.setToken(token);
    if (!token) {
      setReady(true);
      return () => setUnauthorizedHandler(null);
    }
    api
      .account()
      .then(setView)
      .catch(() => {
        setToken(null);
        setView(null);
        marketSocket.setToken(null);
      })
      .finally(() => setReady(true));
    return () => setUnauthorizedHandler(null);
  }, []);

  const adopt = useCallback(async (result: AuthResult) => {
    setToken(result.token);
    marketSocket.setToken(result.token);
    setView(await api.account());
    return result;
  }, []);

  const value = useMemo<AuthValue>(
    () => ({
      view,
      ready,
      register: (nickname) => api.register(nickname).then(adopt),
      login: (nickname) => api.login(nickname).then(adopt),
      logout: () => {
        setToken(null);
        marketSocket.setToken(null);
        setView(null);
      },
      refresh,
    }),
    [view, ready, adopt, refresh],
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}

export function useAuth(): AuthValue {
  const ctx = useContext(AuthContext);
  if (!ctx) throw new Error("useAuth 只能在 AuthProvider 内使用");
  return ctx;
}
