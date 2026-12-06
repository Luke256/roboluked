import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { OverviewResponse } from "../api/types.ts";
import { ActivityChart, type ChartMetric } from "../components/ActivityChart.tsx";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtDuration, fmtNum, fmtShortTime, fmtTime } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

export function OverviewPage() {
  const app = useContext(AppContext);
  const [windowRange, setWindowRange] = createSignal<"24h" | "7d" | "30d">("24h");
  const [chartMetric, setChartMetric] = createSignal<ChartMetric>("traces");
  const [data, setData] = createSignal<OverviewResponse | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("概要", "Bot 全体の稼働状況・LLM 呼び出し・ジョブ実行サマリー");
  });

  createEffect(
    () => ({ win: windowRange(), tick: app.refreshTick() }),
    ({ win }) => {
      let cancelled = false;
      setLoading((prev) => (data() === null ? true : prev));
      setError(null);
      apiFetch<OverviewResponse>(`/api/overview?window=${encodeURIComponent(win)}`)
        .then((res) => {
          if (cancelled) return;
          setData(res);
          app.applyOverviewIndicators(res);
        })
        .catch((err: unknown) => {
          if (cancelled) return;
          setError(err instanceof Error ? err.message : String(err));
          app.applyOverviewIndicators(null);
        })
        .finally(() => {
          if (!cancelled) setLoading(false);
        });
      return () => {
        cancelled = true;
      };
    },
  );

  return (
    <>
      <Show when={error()}>
        {(msg) => <div class="error-banner">読み込みに失敗しました: {msg()}</div>}
      </Show>

      <Show
        when={!loading() || data() !== null}
        fallback={<div class="loading-box">読み込み中…</div>}
      >
        <Show when={data()}>
          {(ov) => {
            const dailyPct = () => {
              const lim = ov().llm.daily_limit;
              if (lim <= 0) return 0;
              return Math.min(100, Math.round((ov().llm.live_daily_calls / lim) * 100));
            };
            const cachePct = () => Math.round((ov().traces_summary.cache_hit_rate || 0) * 100);
            const jobs = () => ov().counts.jobs || {};

            return (
              <>
                <div class="toolbar">
                  <div class="segmented">
                    <For each={["24h", "7d", "30d"] as const}>
                      {(w) => (
                        <button
                          type="button"
                          class={{ active: windowRange() === w }}
                          onClick={() => setWindowRange(w)}
                        >
                          {w}
                        </button>
                      )}
                    </For>
                  </div>
                  <span class="muted" style={{ "font-size": "12px" }}>
                    最終更新: <span class="mono">{fmtTime(ov().now)}</span>
                  </span>
                  <Show when={ov().running_jobs.length > 0}>
                    <span class="badge badge-accent">
                      実行中ジョブ: {ov().running_jobs.join(", ")}
                    </span>
                  </Show>
                  <Show when={!ov().llm.trace_recording}>
                    <span class="badge badge-warn">agent_trace 無効</span>
                  </Show>
                </div>

                <div class="grid grid-kpi" style={{ "margin-bottom": "16px" }}>
                  <div class="card">
                    <div class="kpi-label">本日の LLM 呼び出し枠</div>
                    <div class="kpi-value">
                      {fmtNum(ov().llm.live_daily_calls)}{" "}
                      <span class="muted" style={{ "font-size": "15px" }}>
                        / {ov().llm.daily_limit > 0 ? fmtNum(ov().llm.daily_limit) : "∞"}
                      </span>
                    </div>
                    <div class="kpi-sub">
                      DB記録(本日): {fmtNum(ov().llm.today_trace_calls)}回 ·{" "}
                      {fmtNum(ov().llm.today_trace_tokens)} tok
                    </div>
                    <Show when={ov().llm.daily_limit > 0}>
                      <div class="progress-track">
                        <div
                          class="progress-fill"
                          style={{
                            width: `${dailyPct()}%`,
                            background: dailyPct() > 85 ? "var(--danger)" : "var(--accent)",
                          }}
                        />
                      </div>
                    </Show>
                  </div>

                  <div class="card">
                    <div class="kpi-label">Agent トレース ({ov().window})</div>
                    <div class="kpi-value">{fmtNum(ov().traces_summary.total)}</div>
                    <div class="kpi-sub">
                      LLM {fmtNum(ov().traces_summary.llm_calls)}回 · Tool{" "}
                      {fmtNum(ov().traces_summary.tool_calls)}回 · 平均{" "}
                      {fmtDuration(ov().traces_summary.avg_duration_ms)}
                    </div>
                    <div class="kpi-sub" style={{ "margin-top": "4px" }}>
                      <Show
                        when={ov().traces_summary.errors > 0}
                        fallback={<span class="text-ok">ターンエラー 0</span>}
                      >
                        <span class="text-danger">ターンエラー {ov().traces_summary.errors}</span>
                      </Show>
                      <Show when={ov().traces_summary.tool_error_traces > 0}>
                        {" · "}
                        <span class="text-warn">
                          ツール失敗含 {ov().traces_summary.tool_error_traces}
                        </span>
                      </Show>
                    </div>
                  </div>

                  <div class="card">
                    <div class="kpi-label">トークン消費 ({ov().window})</div>
                    <div class="kpi-value">{fmtNum(ov().traces_summary.total_tokens)}</div>
                    <div class="kpi-sub">
                      Prompt {fmtNum(ov().traces_summary.prompt_tokens)} · Output{" "}
                      {fmtNum(ov().traces_summary.output_tokens)}
                    </div>
                    <div class="kpi-sub">
                      Thought {fmtNum(ov().traces_summary.thought_tokens)} · Cache{" "}
                      <span class="text-ok">{cachePct()}%</span> (
                      {fmtNum(ov().traces_summary.cached_tokens)})
                    </div>
                  </div>

                  <div class="card">
                    <div class="kpi-label">ジョブ実行 ({ov().window})</div>
                    <div class="kpi-value">{fmtNum(ov().job_runs_summary.total)}</div>
                    <div class="kpi-sub">
                      通知 {fmtNum(ov().job_runs_summary.notified)}回 ·{" "}
                      <Show
                        when={ov().job_runs_summary.failed > 0}
                        fallback={<span class="text-ok">失敗 0</span>}
                      >
                        <span class="text-danger">失敗 {ov().job_runs_summary.failed}</span>
                      </Show>
                    </div>
                    <div class="kpi-sub">
                      Active {jobs().active || 0} / Paused {jobs().paused || 0} / Broken{" "}
                      <span class={{ "text-danger": (jobs().broken || 0) > 0 }}>
                        {jobs().broken || 0}
                      </span>
                    </div>
                  </div>

                  <div class="card">
                    <div class="kpi-label">承認・記憶・リマインダー</div>
                    <div class="kpi-value">
                      {fmtNum(ov().counts.pending_approvals)}{" "}
                      <span class="muted" style={{ "font-size": "13px" }}>
                        承認待ち
                      </span>
                    </div>
                    <div class="kpi-sub">有効な記憶: {fmtNum(ov().counts.active_memories)} 件</div>
                    <div class="kpi-sub">
                      予約中リマインダー: {fmtNum(ov().counts.pending_reminders)} 件
                    </div>
                  </div>
                </div>

                <div class="grid grid-2" style={{ "margin-bottom": "16px" }}>
                  <div class="card">
                    <div class="card-header">
                      <h2 class="card-title">時系列アクティビティ ({ov().window})</h2>
                      <div class="segmented">
                        <button
                          type="button"
                          class={{ active: chartMetric() === "traces" }}
                          onClick={() => setChartMetric("traces")}
                        >
                          トレース
                        </button>
                        <button
                          type="button"
                          class={{ active: chartMetric() === "tokens" }}
                          onClick={() => setChartMetric("tokens")}
                        >
                          トークン
                        </button>
                        <button
                          type="button"
                          class={{ active: chartMetric() === "jobs" }}
                          onClick={() => setChartMetric("jobs")}
                        >
                          ジョブ実行
                        </button>
                      </div>
                    </div>
                    <ActivityChart buckets={ov().buckets} metric={chartMetric()} />
                  </div>

                  <div class="card">
                    <div class="card-header">
                      <h2 class="card-title">Dispatcher・配信ガード状態</h2>
                      <Show
                        when={ov().dispatcher?.suppressed_reason}
                        fallback={<span class="badge badge-ok">casual 配信可能</span>}
                      >
                        {(reason) => (
                          <span class="badge badge-warn">casual 抑制中: {reason()}</span>
                        )}
                      </Show>
                    </div>
                    <div class="kv-grid" style={{ "margin-bottom": "14px" }}>
                      <div>
                        <div class="kv-label">接続済みフロントエンド</div>
                        <div class="kv-val">
                          <Show
                            when={(ov().dispatcher?.registered_sinks?.length ?? 0) > 0}
                            fallback={<span class="muted">なし (管理専用/未接続)</span>}
                          >
                            {ov().dispatcher?.registered_sinks.join(", ")}
                          </Show>
                        </div>
                      </div>
                      <div>
                        <div class="kv-label">おやすみ時間</div>
                        <div class="kv-val">
                          <Show when={ov().dispatcher?.quiet_hours_enabled} fallback="無効">
                            {ov().dispatcher?.quiet_hours_start} –{" "}
                            {ov().dispatcher?.quiet_hours_end}{" "}
                            <Show when={ov().dispatcher?.quiet_hours_active}>
                              <span class="badge badge-warn">現在おやすみ中</span>
                            </Show>
                          </Show>
                        </div>
                      </div>
                      <div>
                        <div class="kv-label">本日の casual 通知</div>
                        <div class="kv-val mono">
                          {fmtNum(ov().dispatcher?.casual_daily_count)} /{" "}
                          {fmtNum(ov().dispatcher?.casual_daily_limit)}
                        </div>
                      </div>
                      <div>
                        <div class="kv-label">
                          最終 casual 通知 (クールダウン{" "}
                          {ov().dispatcher?.casual_cooldown_minutes ?? 0}分)
                        </div>
                        <div class="kv-val mono">
                          {ov().dispatcher?.last_casual_at
                            ? fmtShortTime(ov().dispatcher?.last_casual_at)
                            : "—"}
                        </div>
                      </div>
                    </div>

                    <h3 class="card-title" style={{ margin: "12px 0 8px" }}>
                      モデル・モード別内訳 ({ov().window})
                    </h3>
                    <div class="table-wrap">
                      <table>
                        <thead>
                          <tr>
                            <th>Mode / Model</th>
                            <th>件数</th>
                            <th>LLM回</th>
                            <th>Tokens</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For each={ov().traces_summary.by_mode}>
                            {(m) => (
                              <tr>
                                <td>
                                  <StatusBadge value={m.mode} />
                                </td>
                                <td class="mono">
                                  {m.traces}
                                  <Show when={m.errors > 0}>
                                    {" "}
                                    <span class="text-danger">({m.errors}err)</span>
                                  </Show>
                                </td>
                                <td class="mono">{m.llm_calls}</td>
                                <td class="mono">{fmtNum(m.total_tokens)}</td>
                              </tr>
                            )}
                          </For>
                          <For each={ov().traces_summary.by_model}>
                            {(m) => (
                              <tr>
                                <td class="mono" style={{ "font-size": "12px" }}>
                                  {m.model}
                                </td>
                                <td class="mono">{m.traces}</td>
                                <td class="mono">{m.llm_calls}</td>
                                <td class="mono">{fmtNum(m.total_tokens)}</td>
                              </tr>
                            )}
                          </For>
                          <Show when={ov().traces_summary.by_mode.length === 0}>
                            <tr>
                              <td colspan={4} class="muted">
                                この期間のトレースはありません
                              </td>
                            </tr>
                          </Show>
                        </tbody>
                      </table>
                    </div>
                  </div>
                </div>

                <div class="grid grid-2">
                  <div class="card">
                    <div class="card-header">
                      <h2 class="card-title">直近の Agent トレース</h2>
                      <a href="#/traces" class="btn btn-ghost btn-sm">
                        すべて見る →
                      </a>
                    </div>
                    <div class="table-wrap">
                      <table>
                        <thead>
                          <tr>
                            <th>時刻</th>
                            <th>Mode</th>
                            <th>入力</th>
                            <th>Tool</th>
                            <th>結果</th>
                            <th>時間</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For
                            each={ov().recent_traces}
                            fallback={
                              <tr>
                                <td colspan={6} class="muted">
                                  トレースがありません
                                </td>
                              </tr>
                            }
                          >
                            {(t) => (
                              <tr class="clickable" onClick={() => navigate(`/traces/${t.id}`)}>
                                <td class="mono" style={{ "white-space": "nowrap" }}>
                                  {fmtShortTime(t.created_at)}
                                </td>
                                <td>
                                  <StatusBadge value={t.mode} />
                                </td>
                                <td
                                  class="cell-preview"
                                  style={{ "max-width": "220px" }}
                                  title={t.user_input_preview}
                                >
                                  {t.user_input_preview || "—"}
                                </td>
                                <td class="mono">
                                  {t.tool_calls}
                                  <Show when={t.tool_error_count > 0}>
                                    {" "}
                                    <span class="text-danger">!</span>
                                  </Show>
                                </td>
                                <td>
                                  <StatusBadge value={t.final_action} />
                                </td>
                                <td class="mono">{fmtDuration(t.duration_ms)}</td>
                              </tr>
                            )}
                          </For>
                        </tbody>
                      </table>
                    </div>
                  </div>

                  <div class="card">
                    <div class="card-header">
                      <h2 class="card-title">直近のエラー・異常</h2>
                      <a href="#/traces?errors_only=true" class="btn btn-ghost btn-sm">
                        エラー一覧 →
                      </a>
                    </div>
                    <div class="table-wrap">
                      <table>
                        <thead>
                          <tr>
                            <th>時刻</th>
                            <th>種別</th>
                            <th>対象</th>
                            <th>概要</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For
                            each={ov().recent_errors}
                            fallback={
                              <tr>
                                <td colspan={4} class="text-ok">
                                  直近のエラーはありません 🎉
                                </td>
                              </tr>
                            }
                          >
                            {(e) => (
                              <tr
                                class="clickable"
                                onClick={() => {
                                  if (e.kind === "agent_trace") navigate(`/traces/${e.id}`);
                                  else navigate(`/jobs/${encodeURIComponent(e.label)}`);
                                }}
                              >
                                <td class="mono" style={{ "white-space": "nowrap" }}>
                                  {fmtShortTime(e.created_at)}
                                </td>
                                <td>
                                  <StatusBadge
                                    value={e.kind === "agent_trace" ? "error" : "failed"}
                                  />
                                </td>
                                <td class="mono">
                                  {e.label}
                                  {e.job_id ? ` / ${e.job_id}` : ""}
                                </td>
                                <td
                                  class="cell-preview"
                                  style={{ "max-width": "260px" }}
                                  title={e.summary}
                                >
                                  {e.summary || "—"}
                                </td>
                              </tr>
                            )}
                          </For>
                        </tbody>
                      </table>
                    </div>
                  </div>
                </div>
              </>
            );
          }}
        </Show>
      </Show>
    </>
  );
}
