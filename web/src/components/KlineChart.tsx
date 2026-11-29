import { useEffect, useRef, useState } from "react";
import { ColorType, CrosshairMode, LineStyle, createChart, type IChartApi, type ISeriesApi, type SeriesMarker, type Time, type UTCTimestamp } from "lightweight-charts";
import { api } from "../api/client";
import type { Interval, Kline, SymbolState } from "../api/types";
import { toNumber } from "../api/types";
import { marketSocket } from "../api/ws";
import { chartTime, fmtInt } from "../lib/format";

const INTERVALS: Interval[] = ["1m", "5m", "15m", "1h", "1d"];
const INTERVAL_LABEL: Record<Interval, string> = { "1m": "1分", "5m": "5分", "15m": "15分", "1h": "1时", "1d": "日K" };

type Candle = { time: UTCTimestamp | string; open: number; high: number; low: number; close: number };
type Vol = { time: UTCTimestamp | string; value: number; color: string };

const UP = "#ff5d6c";
const DOWN = "#1fce8b";
const DAY = 86_400_000;

/** Daily history is longer than the 2000-bar cap, so page forward from the debut. */
async function loadBars(code: string, interval: Interval): Promise<Kline[]> {
  if (interval !== "1d") return api.klines(code, interval, { limit: 500 });
  const all: Kline[] = [];
  let from = 0;
  for (let page = 0; page < 8; page++) {
    const batch = await api.klines(code, "1d", { from, limit: 2000 });
    if (batch.length === 0) break;
    all.push(...batch);
    if (batch.length < 2000) break;
    from = batch[batch.length - 1].time + DAY;
  }
  return all;
}

function barTime(bar: Kline): UTCTimestamp | string {
  if (bar.interval === "1d") return new Date(bar.time + 8 * 3_600_000).toISOString().slice(0, 10);
  return chartTime(bar.time) as UTCTimestamp;
}

function toCandle(bar: Kline): Candle {
  return { time: barTime(bar), open: toNumber(bar.open), high: toNumber(bar.high), low: toNumber(bar.low), close: toNumber(bar.close) };
}

function toVol(bar: Kline): Vol {
  const up = toNumber(bar.close) >= toNumber(bar.open);
  return { time: barTime(bar), value: bar.volume, color: up ? "rgba(255,93,108,0.55)" : "rgba(31,206,139,0.5)" };
}

export function KlineChart({ code, state }: { code: string; state: SymbolState | null }) {
  const box = useRef<HTMLDivElement>(null);
  const chartRef = useRef<IChartApi | null>(null);
  const candleRef = useRef<ISeriesApi<"Candlestick"> | null>(null);
  const volumeRef = useRef<ISeriesApi<"Histogram"> | null>(null);
  const [interval, setInterval_] = useState<Interval>("1d");
  const [simulated, setSimulated] = useState(false);
  const [readout, setReadout] = useState<string>("");
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const chart = createChart(el, {
      autoSize: true,
      layout: {
        background: { type: ColorType.Solid, color: "transparent" },
        textColor: "#8b97a8",
        fontFamily: "WenQuanYi Micro Hei, sans-serif",
        attributionLogo: false,
      },
      grid: { vertLines: { color: "#1c2433" }, horzLines: { color: "#1c2433" } },
      crosshair: { mode: CrosshairMode.Normal },
      rightPriceScale: { borderColor: "#2a3344" },
      timeScale: { borderColor: "#2a3344", timeVisible: true, secondsVisible: false },
      handleScroll: true,
      handleScale: true,
    });
    const candles = chart.addCandlestickSeries({
      upColor: UP,
      downColor: DOWN,
      borderUpColor: UP,
      borderDownColor: DOWN,
      wickUpColor: UP,
      wickDownColor: DOWN,
    });
    const volume = chart.addHistogramSeries({ priceFormat: { type: "volume" }, priceScaleId: "vol" });
    chart.priceScale("vol").applyOptions({ scaleMargins: { top: 0.78, bottom: 0 } });
    chart.subscribeCrosshairMove((param) => {
      const bar = param.seriesData.get(candles) as Candle | undefined;
      const vol = param.seriesData.get(volume) as Vol | undefined;
      if (!bar) {
        setReadout("");
        return;
      }
      setReadout(`开 ${bar.open.toFixed(2)}  高 ${bar.high.toFixed(2)}  低 ${bar.low.toFixed(2)}  收 ${bar.close.toFixed(2)}  量 ${fmtInt(vol?.value ?? 0)}`);
    });
    chartRef.current = chart;
    candleRef.current = candles;
    volumeRef.current = volume;
    return () => {
      chart.remove();
      chartRef.current = null;
    };
  }, []);

  useEffect(() => {
    const candles = candleRef.current;
    const volume = volumeRef.current;
    if (!candles || !volume) return;
    let alive = true;
    setError(null);
    loadBars(code, interval)
      .then(async (bars) => {
        if (!alive || bars.length === 0) return;
        candles.setData(bars.map(toCandle));
        const traded = bars.some((bar) => bar.volume > 0);
        volume.applyOptions({ visible: traded });
        if (traded) volume.setData(bars.map(toVol));
        const firstLive = bars.find((bar) => !bar.simulated);
        const markers: SeriesMarker<Time>[] =
          firstLive && interval !== "1d"
            ? [{ time: barTime(firstLive), position: "aboveBar", color: "#7aa2ff", shape: "circle", text: "赛果盘" }]
            : [];
        if (interval === "1d" && import.meta.env.VITE_ESM_MOCK === "1") {
          const { careerMarkers } = await import("../mock/career");
          for (const mark of careerMarkers()) {
            markers.push({
              time: mark.time,
              position: mark.up ? "aboveBar" : "belowBar",
              color: mark.up ? "#ff5d6c" : "#1fce8b",
              shape: mark.up ? "arrowUp" : "arrowDown",
              text: mark.text,
            });
          }
        }
        candles.setMarkers(markers);
        setSimulated(bars.some((bar) => bar.simulated));
        const scale = chartRef.current?.timeScale();
        if (!scale) return;
        // A career is ~2800 daily bars. The default minimum bar width clips the left years.
        scale.applyOptions({ minBarSpacing: interval === "1d" ? 0.01 : 0.5 });
        if (interval === "1d" || !firstLive) scale.fitContent();
        else scale.setVisibleRange({ from: barTime(firstLive) as UTCTimestamp, to: barTime(bars[bars.length - 1]) as UTCTimestamp });
      })
      .catch((err: unknown) => {
        if (alive) setError(err instanceof Error ? err.message : "K 线加载失败");
      });
    const stop = marketSocket.subscribe<Kline>(`kline:${code}:${interval}`, (env) => {
      if (env.data.interval !== interval) return;
      candles.update(toCandle(env.data));
      volume.update(toVol(env.data));
    });
    return () => {
      alive = false;
      stop();
    };
  }, [code, interval]);

  useEffect(() => {
    const candles = candleRef.current;
    if (!candles || !state) return;
    const lines = [
      { price: toNumber(state.rp), color: "#7aa2ff", title: "参考价" },
      { price: toNumber(state.limit_up), color: "rgba(255,93,108,0.7)", title: "涨停" },
      { price: toNumber(state.limit_down), color: "rgba(31,206,139,0.7)", title: "跌停" },
    ];
    const handles = lines.map((line) =>
      candles.createPriceLine({ ...line, lineWidth: 1, lineStyle: LineStyle.Dashed, axisLabelVisible: true }),
    );
    return () => handles.forEach((handle) => candles.removePriceLine(handle));
  }, [state?.rp, state?.limit_up, state?.limit_down]);

  return (
    <section className="panel chart-panel">
      <header className="panel-head">
        <div className="seg" role="tablist" aria-label="K 线周期">
          {INTERVALS.map((item) => (
            <button key={item} role="tab" aria-selected={item === interval} className={item === interval ? "on" : ""} onClick={() => setInterval_(item)}>
              {INTERVAL_LABEL[item]}
            </button>
          ))}
        </div>
        <span className="readout">{readout}</span>
        {simulated && <span className="tag tag-sim">含模拟数据</span>}
      </header>
      <div className="chart-box" ref={box} />
      {error && <p className="error-line">{error}</p>}
      {interval === "1d" && simulated && (
        <p className="chart-note">
          日 K 从出道日 2019-02-25（收盘 100）到 2026-11-29，全部是模拟数据。冠军和杯赛抬升；下跌来自赛果失利或极低 KDA，没有单独的新闻来源，依据 Leaguepedia 赛果（CC BY-SA 3.0）。右侧盘口仍是契约里的演示价，不是这条走势的末端。
        </p>
      )}
      {interval !== "1d" && simulated && <p className="chart-note">回填区间为模型 K 线，不是真实成交，已标注“模拟数据”。赛果盘开盘以圆点标出。</p>}
    </section>
  );
}
