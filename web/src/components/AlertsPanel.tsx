import { useEffect, useState } from "react";
import { ApiFailure, api } from "../api/client";
import type { Alert } from "../api/types";
import { fmtDateTime } from "../lib/format";
import { ALERT_KIND_LABEL, CONFIDENCE_LABEL } from "../lib/labels";

export function AlertsPanel({ code }: { code: string }) {
  const [items, setItems] = useState<Alert[] | null>(null);
  const [disclaimer, setDisclaimer] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [reported, setReported] = useState<string | null>(null);

  useEffect(() => {
    let alive = true;
    api
      .alerts(code)
      .then((res) => {
        if (!alive) return;
        setItems(res.items);
        setDisclaimer(res.disclaimer ?? "");
      })
      .catch((err: unknown) => {
        if (alive) setError(err instanceof Error ? err.message : "异动加载失败");
      });
    return () => {
      alive = false;
    };
  }, [code]);

  if (error) return <p className="error-line">{error}</p>;
  if (!items) return <p className="empty">异动加载中…</p>;
  if (items.length === 0) return <p className="empty">近 7 天没有异动</p>;

  return (
    <div className="alerts">
      {items.map((alert) => (
        <article key={alert.id} className="alert">
          <header>
            <b>{ALERT_KIND_LABEL[alert.kind] ?? alert.kind}</b>
            <span className="muted">{fmtDateTime(alert.trigger_at)} · 置信度{CONFIDENCE_LABEL[alert.confidence]} · {alert.narrative_source === "template" ? "模板" : alert.narrative_source === "model" ? "模型" : "兜底"}</span>
          </header>
          <p>{alert.narrative}</p>
          <ul>
            {alert.causes.map((cause) => (
              <li key={cause.id}>{cause.phrase}</li>
            ))}
          </ul>
          <button
            className="text-btn"
            onClick={() => {
              api
                .reportAlert(alert.id, "页面举报")
                .then(() => setReported(alert.id))
                .catch((err: unknown) => setReported(err instanceof ApiFailure ? err.message : "提交失败"));
            }}
          >
            {reported === alert.id ? "已提交纠错" : reported && reported !== alert.id ? reported : "举报纠错"}
          </button>
        </article>
      ))}
      {disclaimer && <p className="chart-note">{disclaimer}</p>}
    </div>
  );
}
