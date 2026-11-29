import { useEffect, useRef, useState } from "react";
import { api } from "../api/client";
import type { DepthSnapshot, Fill, Order, SymbolState, SymbolView, Ticker, Trade } from "../api/types";
import { marketSocket, type WsStatus } from "../api/ws";

export interface SymbolStream {
  view: SymbolView | null;
  depth: DepthSnapshot | null;
  trades: Trade[];
  error: string | null;
  wsStatus: WsStatus;
}

/** REST snapshot first, then the public channels of contracts/ws.md. */
export function useSymbolStream(code: string): SymbolStream {
  const [view, setView] = useState<SymbolView | null>(null);
  const [depth, setDepth] = useState<DepthSnapshot | null>(null);
  const [trades, setTrades] = useState<Trade[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [wsStatus, setWsStatus] = useState<WsStatus>(marketSocket.getStatus());

  useEffect(() => {
    let alive = true;
    setView(null);
    setDepth(null);
    setTrades([]);
    setError(null);
    Promise.all([api.symbol(code), api.depth(code, 10), api.trades(code, 40)])
      .then(([nextView, nextDepth, nextTrades]) => {
        if (!alive) return;
        setView(nextView);
        setDepth(nextDepth);
        setTrades(nextTrades);
      })
      .catch((err: unknown) => {
        if (alive) setError(err instanceof Error ? err.message : "行情加载失败");
      });

    const stop = [
      marketSocket.onStatus(setWsStatus),
      marketSocket.subscribe<Ticker>(`ticker:${code}`, (env) => {
        setView((current) =>
          current && current.stock.code === code ? { ...current, ticker: env.data, state: { ...current.state, last: env.data.last } } : current,
        );
      }),
      marketSocket.subscribe<DepthSnapshot>(`depth:${code}`, (env) => setDepth(env.data)),
      marketSocket.subscribe<Trade[] | Trade>(`trade:${code}`, (env) => {
        if (env.type === "snapshot" && Array.isArray(env.data)) setTrades([...env.data].reverse());
        else if (!Array.isArray(env.data)) {
          const trade = env.data;
          setTrades((list) => [trade, ...list.filter((item) => item.id !== trade.id)].slice(0, 80));
        }
      }),
      marketSocket.subscribe<SymbolState>(`state:${code}`, (env) => {
        setView((current) => (current && current.stock.code === code ? { ...current, state: env.data } : current));
      }),
    ];
    return () => {
      alive = false;
      stop.forEach((fn) => fn());
    };
  }, [code]);

  return { view, depth, trades, error, wsStatus };
}

export function useMyActivity(enabled: boolean, onFill?: () => void) {
  const [orders, setOrders] = useState<Order[] | null>(null);
  const [fills, setFills] = useState<Fill[] | null>(null);
  const onFillRef = useRef(onFill);
  onFillRef.current = onFill;

  useEffect(() => {
    if (!enabled) {
      setOrders(null);
      setFills(null);
      return;
    }
    let alive = true;
    api.orders({ limit: 100 }).then((items) => {
      if (alive) setOrders(items);
    });
    api.fills({ limit: 100 }).then((items) => {
      if (alive) setFills(items);
    });
    const stopOrders = marketSocket.subscribe<Order>("orders", (env) => {
      setOrders((list) => [env.data, ...(list ?? []).filter((order) => order.id !== env.data.id)]);
    });
    const stopFills = marketSocket.subscribe<Fill>("fills", (env) => {
      setFills((list) => [env.data, ...(list ?? [])].slice(0, 200));
      onFillRef.current?.();
    });
    return () => {
      alive = false;
      stopOrders();
      stopFills();
    };
  }, [enabled]);

  return { orders, fills };
}
