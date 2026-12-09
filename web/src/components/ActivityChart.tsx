import { For, Show, createMemo } from "solid-js";
import type { TimeBucket } from "../api/types.ts";
import { fmtNum } from "../lib/format.ts";

export type ChartMetric = "traces" | "tokens" | "jobs";

export function ActivityChart(props: { buckets: TimeBucket[]; metric: ChartMetric }) {
  const width = 680;
  const height = 175;
  const padL = 36;
  const padR = 10;
  const padT = 14;
  const padB = 26;
  const plotW = width - padL - padR;
  const plotH = height - padT - padB;

  const computed = createMemo(() => {
    const list = props.buckets;
    const metric = props.metric;
    const vals = list.map((b) =>
      metric === "tokens" ? b.total_tokens : metric === "jobs" ? b.job_runs : b.traces,
    );
    const errs = list.map((b) =>
      metric === "jobs" ? b.job_run_errors : metric === "traces" ? b.trace_errors : 0,
    );
    const maxVal = Math.max(1, ...vals);
    const stepW = list.length > 0 ? plotW / list.length : plotW;
    const barW = Math.max(4, Math.min(26, stepW * 0.68));
    const labelEvery = list.length > 16 ? 4 : list.length > 10 ? 2 : 1;
    const fill =
      metric === "tokens" ? "var(--violet)" : metric === "jobs" ? "var(--ok)" : "var(--accent)";

    const grids = [0, 0.5, 1].map((r) => {
      const y = padT + plotH * (1 - r);
      const raw = Math.round(maxVal * r);
      const text = raw >= 1000 ? `${(raw / 1000).toFixed(1)}k` : String(raw);
      return { y, text };
    });

    const bars = list.map((b, i) => {
      const v = vals[i] ?? 0;
      const e = errs[i] ?? 0;
      const bh = (v / maxVal) * plotH;
      const eh = (e / maxVal) * plotH;
      const x = padL + i * stepW + (stepW - barW) / 2;
      const y = padT + plotH - bh;
      const showLabel = i % labelEvery === 0 || i === list.length - 1;
      return {
        label: b.label,
        v,
        e,
        x,
        y,
        bh: v > 0 ? Math.max(2, bh) : 0,
        ey: padT + plotH - eh,
        eh: e > 0 ? Math.max(2, eh) : 0,
        barW,
        centerX: x + barW / 2,
        showLabel,
        title: `${b.label}: ${fmtNum(v)}${e > 0 ? ` (error ${e})` : ""}`,
      };
    });

    return { grids, bars, fill };
  });

  return (
    <Show when={props.buckets.length > 0} fallback={<div class="empty-box">データなし</div>}>
      <div class="chart-wrap">
        <svg class="chart-svg" viewBox={`0 0 ${width} ${height}`} preserveAspectRatio="xMidYMid meet">
          <For each={computed().grids}>
            {(g) => (
              <>
                <line
                  x1={padL}
                  y1={g.y}
                  x2={width - padR}
                  y2={g.y}
                  stroke="var(--border)"
                  stroke-dasharray="3,3"
                />
                <text
                  x={padL - 5}
                  y={g.y + 4}
                  text-anchor="end"
                  font-size="10"
                  fill="var(--text-dim)"
                  font-family="var(--font-mono)"
                >
                  {g.text}
                </text>
              </>
            )}
          </For>
          <For each={computed().bars}>
            {(bar) => (
              <g>
                <title>{bar.title}</title>
                <rect
                  x={bar.x}
                  y={bar.y}
                  width={bar.barW}
                  height={bar.bh}
                  rx="2"
                  fill={computed().fill}
                  opacity="0.88"
                />
                <Show when={bar.eh > 0}>
                  <rect
                    x={bar.x}
                    y={bar.ey}
                    width={bar.barW}
                    height={bar.eh}
                    rx="2"
                    fill="var(--danger)"
                  />
                </Show>
                <Show when={bar.showLabel}>
                  <text
                    x={bar.centerX}
                    y={height - 7}
                    text-anchor="middle"
                    font-size="10"
                    fill="var(--text-dim)"
                    font-family="var(--font-mono)"
                  >
                    {bar.label}
                  </text>
                </Show>
              </g>
            )}
          </For>
        </svg>
      </div>
    </Show>
  );
}
