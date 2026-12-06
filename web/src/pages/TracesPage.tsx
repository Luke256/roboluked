import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { TraceSummary } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtDuration, fmtNum, fmtShortTime } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

interface TraceListResponse {
  traces: TraceSummary[];
  count: number;
  has_more: boolean;
  oldest_id?: number;
}

export function TracesPage(props: { initialParams: URLSearchParams }) {
  const app = useContext(AppContext);

  const [queryInput, setQueryInput] = createSignal(() => props.initialParams.get("q") || "");
  const [query, setQuery] = createSignal(() => props.initialParams.get("q") || "");
  const [mode, setMode] = createSignal(() => props.initialParams.get("mode") || "");
  const [finalAction, setFinalAction] = createSignal(
    () => props.initialParams.get("final_action") || "",
  );
  const [since, setSince] = createSignal(() => props.initialParams.get("since") || "");
  const [errorsOnly, setErrorsOnly] = createSignal(
    () => props.initialParams.get("errors_only") === "true",
  );

  const [traces, setTraces] = createSignal<TraceSummary[]>([]);
  const [hasMore, setHasMore] = createSignal(false);
  const [oldestID, setOldestID] = createSignal(0);
  const [loading, setLoading] = createSignal(true);
  const [loadingMore, setLoadingMore] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("Agent トレース", "LLM 呼び出し・思考・ツール往復・トークン消費の詳細履歴");
  });

  const buildQuery = (beforeID = 0) => {
    const qs = new URLSearchParams();
    qs.set("limit", "30");
    if (query()) qs.set("q", query());
    if (mode()) qs.set("mode", mode());
    if (finalAction()) qs.set("final_action", finalAction());
    if (since()) qs.set("since", since());
    if (errorsOnly()) qs.set("errors_only", "true");
    if (beforeID > 0) qs.set("before_id", String(beforeID));
    return qs.toString();
  };

  createEffect(
    () => ({
      q: query(),
      mode: mode(),
      action: finalAction(),
      since: since(),
      err: errorsOnly(),
      tick: app.refreshTick(),
    }),
    () => {
      let cancelled = false;
      setLoading(true);
      setError(null);
      apiFetch<TraceListResponse>(`/api/traces?${buildQuery(0)}`)
        .then((res) => {
          if (cancelled) return;
          setTraces(res.traces || []);
          setHasMore(!!res.has_more);
          setOldestID(res.oldest_id || 0);
        })
        .catch((err: unknown) => {
          if (cancelled) return;
          setError(err instanceof Error ? err.message : String(err));
        })
        .finally(() => {
          if (!cancelled) setLoading(false);
        });
      return () => {
        cancelled = true;
      };
    },
  );

  const loadMore = async () => {
    if (loadingMore() || oldestID() <= 0) return;
    setLoadingMore(true);
    try {
      const res = await apiFetch<TraceListResponse>(`/api/traces?${buildQuery(oldestID())}`);
      setTraces((prev) => prev.concat(res.traces || []));
      setHasMore(!!res.has_more);
      setOldestID(res.oldest_id || 0);
    } catch (err) {
      app.toast(err instanceof Error ? err.message : String(err), "danger");
    } finally {
      setLoadingMore(false);
    }
  };

  const applySearch = () => {
    setQuery(queryInput().trim());
  };

  return (
    <>
      <div class="toolbar">
        <input
          type="search"
          class="grow"
          placeholder="キーワード検索 (入力・出力・ツール名・エラー・モデル…)"
          value={queryInput()}
          onInput={(e) => setQueryInput(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") applySearch();
          }}
        />
        <select value={mode()} onChange={(e) => setMode(e.currentTarget.value)}>
          <option value="">すべての Mode</option>
          <option value="chat">chat</option>
          <option value="ambient_chat">ambient_chat</option>
          <option value="auto_job">auto_job</option>
          <option value="llm_wrap">llm_wrap</option>
        </select>
        <select value={finalAction()} onChange={(e) => setFinalAction(e.currentTarget.value)}>
          <option value="">すべての結果</option>
          <option value="reply">reply</option>
          <option value="react">react</option>
          <option value="silent">silent</option>
          <option value="error">error</option>
        </select>
        <select value={since()} onChange={(e) => setSince(e.currentTarget.value)}>
          <option value="">全期間</option>
          <option value="6h">直近 6時間</option>
          <option value="24h">直近 24時間</option>
          <option value="7d">直近 7日</option>
          <option value="30d">直近 30日</option>
        </select>
        <label class="checkbox-pill">
          <input
            type="checkbox"
            checked={errorsOnly()}
            onChange={(e) => setErrorsOnly(e.currentTarget.checked)}
          />
          エラーのみ
        </label>
        <button type="button" class="btn btn-primary btn-sm" onClick={applySearch}>
          検索
        </button>
      </div>

      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <div class="card">
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th>ID / 時刻</th>
                <th>Mode / Model</th>
                <th>ユーザー入力 / 出力プレビュー</th>
                <th>使用ツール</th>
                <th>LLM / Tool</th>
                <th>Tokens (Cache)</th>
                <th>結果</th>
                <th>時間</th>
              </tr>
            </thead>
            <tbody>
              <Show
                when={!loading()}
                fallback={
                  <tr>
                    <td colspan={8} class="loading-box">
                      読み込み中…
                    </td>
                  </tr>
                }
              >
                <For
                  each={traces()}
                  fallback={
                    <tr>
                      <td colspan={8} class="empty-box">
                        条件に一致するトレースがありません
                      </td>
                    </tr>
                  }
                >
                  {(t) => {
                    const cachePct =
                      t.prompt_tokens > 0
                        ? Math.round((t.cached_tokens / t.prompt_tokens) * 100)
                        : 0;
                    return (
                      <tr class="clickable" onClick={() => navigate(`/traces/${t.id}`)}>
                        <td class="mono" style={{ "white-space": "nowrap" }}>
                          <div>
                            <strong>#{t.id}</strong>
                          </div>
                          <div class="dim" style={{ "font-size": "11px" }}>
                            {fmtShortTime(t.created_at)}
                          </div>
                        </td>
                        <td>
                          <div>
                            <StatusBadge value={t.mode} />{" "}
                            <Show when={t.job_id}>
                              <span class="badge badge-violet">{t.job_id}</span>
                            </Show>
                          </div>
                          <div
                            class="mono muted"
                            style={{ "font-size": "11px", "margin-top": "3px" }}
                          >
                            {t.model || "—"}{" "}
                            <Show when={t.escalated}>
                              <span class="text-warn" title="モデルエスカレーション発生">
                                ↑
                              </span>
                            </Show>
                          </div>
                        </td>
                        <td style={{ "max-width": "340px" }}>
                          <div class="cell-preview" title={t.user_input_preview}>
                            {t.user_input_preview || "—"}
                          </div>
                          <Show
                            when={t.error_text}
                            fallback={
                              <Show when={t.final_text_preview}>
                                <div class="cell-preview muted" style={{ "font-size": "12px" }}>
                                  ↳ {t.final_text_preview}
                                </div>
                              </Show>
                            }
                          >
                            <div class="cell-preview text-danger" style={{ "font-size": "12px" }}>
                              ⚠ {t.error_text}
                            </div>
                          </Show>
                        </td>
                        <td style={{ "max-width": "220px" }}>
                          <Show
                            when={(t.tools_used?.length ?? 0) > 0}
                            fallback={<span class="dim">—</span>}
                          >
                            <For each={t.tools_used.slice(0, 4)}>
                              {(name) => (
                                <>
                                  <span class="badge">{name}</span>{" "}
                                </>
                              )}
                            </For>
                            <Show when={t.tools_used.length > 4}>
                              <span class="badge">+{t.tools_used.length - 4}</span>
                            </Show>
                          </Show>
                        </td>
                        <td class="mono" style={{ "white-space": "nowrap" }}>
                          {t.llm_calls} / {t.tool_calls}{" "}
                          <Show when={t.tool_error_count > 0}>
                            <span class="badge badge-danger" title="ツール/ステップ内エラー">
                              {t.tool_error_count} err
                            </span>
                          </Show>
                        </td>
                        <td class="mono" style={{ "white-space": "nowrap" }}>
                          <div>{fmtNum(t.total_tokens)}</div>
                          <div class="dim" style={{ "font-size": "11px" }}>
                            cache {cachePct}%
                          </div>
                        </td>
                        <td>
                          <StatusBadge value={t.final_action} />
                        </td>
                        <td class="mono" style={{ "white-space": "nowrap" }}>
                          {fmtDuration(t.duration_ms)}
                        </td>
                      </tr>
                    );
                  }}
                </For>
              </Show>
            </tbody>
          </table>
        </div>

        <Show when={hasMore()}>
          <div style={{ "margin-top": "12px", "text-align": "center" }}>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              disabled={loadingMore()}
              onClick={loadMore}
            >
              {loadingMore() ? "読み込み中…" : "さらに読み込む"}
            </button>
          </div>
        </Show>
      </div>
    </>
  );
}
