import { For, Show, createEffect, createSignal, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { TraceDetail, TraceStep, TraceUsage } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtDuration, fmtJSON, fmtNum, fmtTime } from "../lib/format.ts";

function countSectionEntries(text: string, header: string): number {
  const idx = text.indexOf(header);
  if (idx < 0) return 0;
  const rest = text.slice(idx + header.length);
  const nextSection = rest.indexOf("\n## ");
  const body = nextSection >= 0 ? rest.slice(0, nextSection) : rest;
  let count = 0;
  for (const line of body.split("\n")) {
    if (line.startsWith("- [")) count++;
  }
  return count;
}

function summarizeTurnInput(text: string): {
  timelineCount: number;
  crossFrontendCount: number;
  channelContextCount: number;
} {
  return {
    timelineCount: countSectionEntries(text, "## 直近のタイムライン (messages)"),
    crossFrontendCount: countSectionEntries(text, "## 他フロントエンドの直近ログ（参考）"),
    channelContextCount: countSectionEntries(
      text,
      "## このチャンネルの直近ログ（参考用・第三者の発言を含む）",
    ),
  };
}

function formatStepUsage(u?: TraceUsage): string {
  if (!u) return "";
  const p = u.PromptTokens ?? u.prompt_tokens ?? 0;
  const o = u.OutputTokens ?? u.output_tokens ?? 0;
  const t = u.ThoughtTokens ?? u.thought_tokens ?? 0;
  const c = u.CachedTokens ?? u.cached_tokens ?? 0;
  return `in=${fmtNum(p)} / out=${fmtNum(o)} / thought=${fmtNum(t)} / cache=${fmtNum(c)}`;
}

export function TraceDetailPage(props: { traceID: string }) {
  const app = useContext(AppContext);
  const [trace, setTrace] = createSignal<TraceDetail | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const [thoughtsOpen, setThoughtsOpen] = createSignal(false);

  createEffect(
    () => ({ id: props.traceID, tick: app.refreshTick() }),
    ({ id }) => {
      app.setPageHeader(`Trace #${id}`, "ステップ別 LLM 呼び出し・思考・ツール入出力の詳細");
      let cancelled = false;
      setLoading(true);
      setError(null);
      apiFetch<TraceDetail>(`/api/traces/${encodeURIComponent(id)}`)
        .then((res) => {
          if (!cancelled) setTrace(res);
        })
        .catch((err: unknown) => {
          if (!cancelled) setError(err instanceof Error ? err.message : String(err));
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
      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <Show
        when={!loading() || trace() !== null}
        fallback={<div class="loading-box">読み込み中…</div>}
      >
        <Show when={trace()}>
          {(tr) => {
            const promptNonCached = () =>
              Math.max(0, (tr().prompt_tokens || 0) - (tr().cached_tokens || 0));
            const denom = () =>
              Math.max(
                1,
                (tr().cached_tokens || 0) +
                  promptNonCached() +
                  (tr().thought_tokens || 0) +
                  (tr().output_tokens || 0),
              );
            const pct = (v: number) => `${((v / denom()) * 100).toFixed(2)}%`;
            const cacheRate = () =>
              tr().prompt_tokens > 0
                ? Math.round((tr().cached_tokens / tr().prompt_tokens) * 100)
                : 0;
            const steps = () => (Array.isArray(tr().steps) ? tr().steps! : []);
            const maxStepDuration = () =>
              Math.max(1, ...steps().map((s) => Number(s.duration_ms || 0)));

            return (
              <>
                <div class="toolbar">
                  <a href="#/traces" class="btn btn-secondary btn-sm">
                    ← トレース一覧へ戻る
                  </a>
                  <Show when={tr().trigger_message_id}>
                    <a
                      href={`#/timeline?around_id=${tr().trigger_message_id}`}
                      class="btn btn-secondary btn-sm"
                    >
                      💬 起点メッセージ #{tr().trigger_message_id} の前後を見る
                    </a>
                  </Show>
                  <Show when={tr().job_id}>
                    <a
                      href={`#/jobs/${encodeURIComponent(tr().job_id!)}`}
                      class="btn btn-secondary btn-sm"
                    >
                      ⚙ ジョブ {tr().job_id} を見る
                    </a>
                  </Show>
                </div>

                <Show when={tr().error_text}>
                  <div class="error-banner">
                    <strong>エラー:</strong> {tr().error_text}
                  </div>
                </Show>

                <div class="card" style={{ "margin-bottom": "16px" }}>
                  <div class="kv-grid" style={{ "margin-bottom": "14px" }}>
                    <div>
                      <div class="kv-label">実行日時</div>
                      <div class="kv-val mono">{fmtTime(tr().created_at)}</div>
                    </div>
                    <div>
                      <div class="kv-label">Mode / 結果</div>
                      <div class="kv-val">
                        <StatusBadge value={tr().mode} /> <StatusBadge value={tr().final_action} />
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">使用モデル</div>
                      <div class="kv-val mono">{tr().model || "—"}</div>
                    </div>
                    <div>
                      <div class="kv-label">LLM / Tool 呼び出し</div>
                      <div class="kv-val mono">
                        {tr().llm_calls} LLM · {tr().tool_calls} Tool
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">所要時間</div>
                      <div class="kv-val mono">{fmtDuration(tr().duration_ms)}</div>
                    </div>
                    <div>
                      <div class="kv-label">総トークン (Cache率)</div>
                      <div class="kv-val mono">
                        {fmtNum(tr().total_tokens)} <span class="text-ok">({cacheRate()}%)</span>
                      </div>
                    </div>
                  </div>

                  <div class="token-bar" title="トークン内訳">
                    <div
                      class="token-seg-cached"
                      style={{ width: pct(tr().cached_tokens || 0) }}
                      title={`Cached: ${fmtNum(tr().cached_tokens)}`}
                    />
                    <div
                      class="token-seg-prompt"
                      style={{ width: pct(promptNonCached()) }}
                      title={`Prompt (uncached): ${fmtNum(promptNonCached())}`}
                    />
                    <div
                      class="token-seg-thought"
                      style={{ width: pct(tr().thought_tokens || 0) }}
                      title={`Thought: ${fmtNum(tr().thought_tokens)}`}
                    />
                    <div
                      class="token-seg-output"
                      style={{ width: pct(tr().output_tokens || 0) }}
                      title={`Output: ${fmtNum(tr().output_tokens)}`}
                    />
                  </div>
                  <div class="token-legend">
                    <span>
                      <span class="legend-dot" style={{ background: "var(--ok)" }} />
                      Cached {fmtNum(tr().cached_tokens)}
                    </span>
                    <span>
                      <span class="legend-dot" style={{ background: "var(--accent)" }} />
                      Prompt(新規) {fmtNum(promptNonCached())}
                    </span>
                    <span>
                      <span class="legend-dot" style={{ background: "var(--violet)" }} />
                      Thought {fmtNum(tr().thought_tokens)}
                    </span>
                    <span>
                      <span class="legend-dot" style={{ background: "var(--warn)" }} />
                      Output {fmtNum(tr().output_tokens)}
                    </span>
                  </div>
                </div>

                <div class="grid grid-2" style={{ "margin-bottom": "16px" }}>
                  <div class="card">
                    <div class="card-header">
                      <h2 class="card-title">User Input / プロンプト入力</h2>
                      <button
                        type="button"
                        class="btn btn-ghost btn-sm"
                        onClick={() => void app.copyText(tr().user_input || "")}
                      >
                        Copy
                      </button>
                    </div>
                    <Show when={tr().trigger_message}>
                      {(tm) => (
                        <div style={{ "margin-bottom": "8px", "font-size": "12px" }}>
                          <StatusBadge value={tm().source} />{" "}
                          <Show when={tm().channel}>
                            <span class="badge">{tm().channel}</span>{" "}
                          </Show>
                          <span class="muted">メッセージ #{tm().id}</span>
                        </div>
                      )}
                    </Show>
                    <pre class="code-block">{tr().user_input || "(empty)"}</pre>
                  </div>

                  <div class="card">
                    <div class="card-header">
                      <h2 class="card-title">Final Output ({tr().final_action})</h2>
                      <button
                        type="button"
                        class="btn btn-ghost btn-sm"
                        onClick={() => void app.copyText(tr().final_text || "")}
                      >
                        Copy
                      </button>
                    </div>
                    <pre class="code-block">{tr().final_text || "(empty)"}</pre>
                  </div>
                </div>

                <div class="card" style={{ "margin-bottom": "16px" }}>
                  <Show
                    when={(tr().turn_input || "").trim().length > 0}
                    fallback={
                      <div class="muted" style={{ "font-size": "12px" }}>
                        Turn Input: 記録なし
                      </div>
                    }
                  >
                    {(() => {
                      const turnText = () => tr().turn_input || "";
                      const summary = () => summarizeTurnInput(turnText());
                      return (
                        <details open>
                          <summary class="trace-details-summary">
                            <span>Turn Input</span>
                            <span class="trace-summary-badges">
                              <Show when={summary().timelineCount > 0}>
                                <span class="badge badge-accent">
                                  タイムライン {summary().timelineCount}
                                </span>
                              </Show>
                              <Show when={summary().crossFrontendCount > 0}>
                                <span class="badge">
                                  他フロント {summary().crossFrontendCount}
                                </span>
                              </Show>
                              <Show when={summary().channelContextCount > 0}>
                                <span class="badge">
                                  チャンネル {summary().channelContextCount}
                                </span>
                              </Show>
                              <span class="muted mono" style={{ "font-size": "11px" }}>
                                {fmtNum(turnText().length)} 文字 / {turnText().split("\n").length} 行
                              </span>
                            </span>
                          </summary>
                          <div style={{ "margin-top": "10px", "text-align": "right" }}>
                            <button
                              type="button"
                              class="btn btn-secondary btn-sm"
                              onClick={() => void app.copyText(turnText())}
                            >
                              Copy
                            </button>
                          </div>
                          <pre class="code-block" style={{ "margin-top": "8px" }}>
                            {turnText()}
                          </pre>
                        </details>
                      );
                    })()}
                  </Show>
                </div>

                <div style={{ "margin-bottom": "16px" }}>
                  <div class="card-header" style={{ "margin-bottom": "10px" }}>
                    <h2 class="card-title">実行ステップ詳細 ({steps().length} ステップ)</h2>
                    <Show when={steps().length > 0}>
                      <button
                        type="button"
                        class="btn btn-secondary btn-sm"
                        onClick={() => setThoughtsOpen((v) => !v)}
                      >
                        {thoughtsOpen() ? "思考プロセスをすべて閉じる" : "思考プロセスをすべて開く"}
                      </button>
                    </Show>
                  </div>

                  <Show when={tr().steps_parse_error}>
                    <div class="error-banner">
                      steps_json パースエラー: {tr().steps_parse_error}
                    </div>
                    <pre class="code-block">{tr().steps_raw || ""}</pre>
                  </Show>

                  <div class="step-list">
                    <For
                      each={steps()}
                      fallback={<div class="card empty-box">記録されたステップはありません</div>}
                    >
                      {(step, idx) => (
                        <StepCard
                          step={step}
                          index={idx()}
                          maxDuration={maxStepDuration()}
                          thoughtsOpen={thoughtsOpen()}
                        />
                      )}
                    </For>
                  </div>
                </div>

                <div class="card">
                  <details>
                    <summary style={{ cursor: "pointer", "font-weight": "700" }}>
                      System Prompt スナップショット ({fmtNum((tr().system_prompt || "").length)}{" "}
                      文字 / {(tr().system_prompt || "").split("\n").length} 行)
                    </summary>
                    <div style={{ "margin-top": "10px", "text-align": "right" }}>
                      <button
                        type="button"
                        class="btn btn-secondary btn-sm"
                        onClick={() => void app.copyText(tr().system_prompt || "")}
                      >
                        System Prompt をコピー
                      </button>
                    </div>
                    <pre class="code-block tall" style={{ "margin-top": "8px" }}>
                      {tr().system_prompt || "(empty)"}
                    </pre>
                  </details>
                </div>
              </>
            );
          }}
        </Show>
      </Show>
    </>
  );
}

function StepCard(props: {
  step: TraceStep;
  index: number;
  maxDuration: number;
  thoughtsOpen: boolean;
}) {
  const app = useContext(AppContext);

  const hasErr = () => {
    const s = props.step;
    const results = s.tool_results ?? [];
    return (
      !!s.error ||
      results.some((r) => r.error || r.rejected || (r.sub_llm_calls ?? []).some((sc) => !!sc.error))
    );
  };

  const pairs = () => {
    const calls = props.step.tool_calls ?? [];
    const results = props.step.tool_results ?? [];
    const len = Math.max(calls.length, results.length);
    return Array.from({ length: len }, (_, i) => ({
      call: calls[i],
      result: results[i],
    }));
  };

  const durPct = () =>
    Math.min(
      100,
      Math.round(((props.step.duration_ms || 0) / Math.max(1, props.maxDuration)) * 100),
    );

  return (
    <div class={["step-card", { "has-error": hasErr(), "is-final": !!props.step.final_synth }]}>
      <div class="step-head">
        <strong class="mono">Step {props.step.step || props.index + 1}</strong>
        <Show when={props.step.profile}>
          <span class="badge">{props.step.profile}</span>
        </Show>
        <Show when={props.step.model}>
          <span class="badge badge-violet">{props.step.model}</span>
        </Show>
        <Show when={props.step.final_synth}>
          <span class="badge badge-ok">final_synth</span>
        </Show>
        <span class="mono muted" style={{ "font-size": "12px" }}>
          {fmtDuration(props.step.duration_ms)}
        </span>
        <Show when={props.step.usage}>
          <span class="mono dim" style={{ "font-size": "11px", "margin-left": "auto" }}>
            {formatStepUsage(props.step.usage)}
          </span>
        </Show>
      </div>

      <div class="progress-track" style={{ height: "4px", margin: "0 0 10px" }}>
        <div
          class="progress-fill"
          style={{
            width: `${durPct()}%`,
            background: hasErr() ? "var(--danger)" : "var(--accent)",
          }}
        />
      </div>

      <Show when={props.step.error}>
        <div class="error-banner">{props.step.error}</div>
      </Show>

      <Show when={(props.step.tools?.length ?? 0) > 0}>
        <div class="step-section">
          <details class="step-meta-box">
            <summary>Tools ({props.step.tools!.length})</summary>
            <div class="tool-chip-list">
              <For each={props.step.tools!}>
                {(toolName) => <span class="badge mono">{toolName}</span>}
              </For>
            </div>
          </details>
        </div>
      </Show>

      <Show when={props.step.system_prompt}>
        <div class="step-section">
          <details class="step-meta-box">
            <summary>
              System Prompt (更新 · {fmtNum(props.step.system_prompt!.length)} 文字)
            </summary>
            <div style={{ "margin-top": "8px", "text-align": "right" }}>
              <button
                type="button"
                class="btn btn-ghost btn-sm"
                onClick={() => void app.copyText(props.step.system_prompt || "")}
              >
                Copy
              </button>
            </div>
            <pre class="code-block" style={{ "margin-top": "6px" }}>
              {props.step.system_prompt}
            </pre>
          </details>
        </div>
      </Show>

      <Show when={props.step.user_message}>
        <div class="step-section">
          <details class="step-meta-box" open>
            <summary>Step Input ({fmtNum(props.step.user_message!.length)} 文字)</summary>
            <div style={{ "margin-top": "8px", "text-align": "right" }}>
              <button
                type="button"
                class="btn btn-ghost btn-sm"
                onClick={() => void app.copyText(props.step.user_message || "")}
              >
                Copy
              </button>
            </div>
            <pre class="code-block" style={{ "margin-top": "6px" }}>
              {props.step.user_message}
            </pre>
          </details>
        </div>
      </Show>

      <Show when={props.step.thoughts}>
        <div class="step-section">
          <details class="thought-box" open={props.thoughtsOpen}>
            <summary>
              💭 Thoughts / 思考プロセス ({fmtNum(props.step.thoughts!.length)} 文字)
            </summary>
            <pre class="code-block" style={{ "margin-top": "8px" }}>
              {props.step.thoughts}
            </pre>
          </details>
        </div>
      </Show>

      <Show when={props.step.model_text}>
        <div class="step-section">
          <div class="step-section-title">
            <span>Model Text</span>
          </div>
          <pre class="code-block">{props.step.model_text}</pre>
        </div>
      </Show>

      <For each={pairs()}>
        {(pair) => {
          const name = pair.call?.name || pair.result?.name || "(unknown)";
          const isErr = !!(pair.result?.error || pair.result?.rejected);
          const argsText = fmtJSON(pair.call?.args ?? {});
          const resText = fmtJSON(
            pair.result?.result ?? (pair.result?.error ? { error: pair.result.error } : null),
          );
          const subCalls = pair.result?.sub_llm_calls ?? [];
          return (
            <div class={["tool-pair", { "tool-error": isErr }]}>
              <div class="tool-pair-head">
                <span class="badge badge-accent">🔧 {name}</span>
                <Show when={pair.result}>
                  <span class="mono muted" style={{ "font-size": "12px" }}>
                    {fmtDuration(pair.result!.duration_ms)}
                  </span>
                </Show>
                <Show when={pair.result?.rejected}>
                  <span class="badge badge-warn">REJECTED</span>
                </Show>
                <Show
                  when={pair.result?.error}
                  fallback={
                    <Show when={pair.result && !pair.result.rejected}>
                      <span class="badge badge-ok">OK</span>
                    </Show>
                  }
                >
                  <span class="badge badge-danger">ERROR</span>
                </Show>
              </div>
              <Show when={pair.result?.error}>
                <div class="error-banner" style={{ "margin-bottom": "8px" }}>
                  {pair.result!.error}
                </div>
              </Show>
              <div class="tool-io-grid">
                <div>
                  <div class="step-section-title">
                    <span>Arguments</span>
                    <button
                      type="button"
                      class="btn btn-ghost btn-sm"
                      onClick={() => void app.copyText(argsText)}
                    >
                      Copy
                    </button>
                  </div>
                  <pre class="code-block">{argsText}</pre>
                </div>
                <div>
                  <div class="step-section-title">
                    <span>Result</span>
                    <button
                      type="button"
                      class="btn btn-ghost btn-sm"
                      onClick={() => void app.copyText(resText)}
                    >
                      Copy
                    </button>
                  </div>
                  <pre class="code-block">{resText}</pre>
                </div>
              </div>
              <Show when={subCalls.length > 0}>
                <div class="sub-llm-box">
                  <strong>Sub-LLM 呼び出し ({subCalls.length}回):</strong>
                  <For each={subCalls}>
                    {(sc) => {
                      const hasDetails = () =>
                        !!(
                          sc.system_prompt ||
                          sc.user_prompt ||
                          sc.response_text ||
                          (sc.sources && sc.sources.length > 0)
                        );
                      return (
                        <div style={{ "margin-top": "6px" }}>
                          <div>
                            • {sc.profile || ""} {sc.model || ""} · {fmtDuration(sc.duration_ms)}
                            <Show when={sc.usage}>
                              {" · total="}
                              {fmtNum(sc.usage!.TotalTokens ?? sc.usage!.total_tokens ?? 0)} tok
                            </Show>
                            <Show when={sc.error}>
                              {" "}
                              <span class="text-danger">ERR: {sc.error}</span>
                            </Show>
                          </div>
                          <Show when={hasDetails()}>
                            <details style={{ "margin-top": "4px" }}>
                              <summary style={{ cursor: "pointer", "font-size": "11px" }}>
                                詳細
                              </summary>
                              <div class="sub-llm-details">
                                <Show when={sc.system_prompt}>
                                  <div>
                                    <div class="step-section-title">
                                      <span>System Prompt</span>
                                    </div>
                                    <pre class="code-block">{sc.system_prompt}</pre>
                                  </div>
                                </Show>
                                <Show when={sc.user_prompt}>
                                  <div>
                                    <div class="step-section-title">
                                      <span>User Prompt</span>
                                    </div>
                                    <pre class="code-block">{sc.user_prompt}</pre>
                                  </div>
                                </Show>
                                <Show when={sc.response_text}>
                                  <div>
                                    <div class="step-section-title">
                                      <span>Response</span>
                                    </div>
                                    <pre class="code-block">{sc.response_text}</pre>
                                  </div>
                                </Show>
                                <Show when={(sc.sources?.length ?? 0) > 0}>
                                  <div>
                                    <div class="step-section-title">
                                      <span>Sources ({sc.sources!.length})</span>
                                    </div>
                                    <ul class="sub-llm-sources">
                                      <For each={sc.sources!}>
                                        {(src) => (
                                          <li>
                                            <a
                                              href={src.url}
                                              target="_blank"
                                              rel="noopener noreferrer"
                                            >
                                              {src.title || src.url}
                                            </a>
                                          </li>
                                        )}
                                      </For>
                                    </ul>
                                  </div>
                                </Show>
                              </div>
                            </details>
                          </Show>
                        </div>
                      );
                    }}
                  </For>
                </div>
              </Show>
            </div>
          );
        }}
      </For>
    </div>
  );
}
