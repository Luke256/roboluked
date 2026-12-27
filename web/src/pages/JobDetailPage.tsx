import { For, Match, Show, Switch, createEffect, createSignal, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ApprovalFileDiff, JobDetailResponse } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { CodeBlock } from "../components/CodeBlock.tsx";
import { DiffFileList } from "../components/DiffView.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtDuration, fmtJSON, fmtNum, fmtShortTime, fmtTime } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

type JobTab = "runs" | "script" | "draft" | "log" | "meta" | "traces";

export function JobDetailPage(props: { jobID: string }) {
  const app = useContext(AppContext);
  const [data, setData] = createSignal<JobDetailResponse | null>(null);
  const [activeTab, setActiveTab] = createSignal<JobTab>("runs");
  const [draftMode, setDraftMode] = createSignal<"diff" | "full">("diff");
  const [initializedForID, setInitializedForID] = createSignal<string>("");
  const [busy, setBusy] = createSignal(false);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  createEffect(
    () => ({ id: props.jobID, tick: app.refreshTick() }),
    ({ id }) => {
      app.setPageHeader(`Job: ${id}`, "スクリプト・設定・直近ログ・実行履歴・関連トレース");
      let cancelled = false;
      setLoading((prev) => (data() === null ? true : prev));
      setError(null);
      apiFetch<JobDetailResponse>(`/api/jobs/${encodeURIComponent(id)}`)
        .then((res) => {
          if (cancelled) return;
          setData(res);
          if (initializedForID() !== id) {
            setInitializedForID(id);
            setActiveTab(res.snapshot.has_meta ? "runs" : "draft");
            setDraftMode(res.snapshot.has_meta ? "diff" : "full");
          }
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

  const postAction = async (act: string, label: string, needConfirm = false, danger = false) => {
    const id = props.jobID;
    const isDraftOnly = data()?.snapshot.has_meta === false;
    if (needConfirm) {
      const ok = await app.confirm(
        `${label}の確認`,
        `ジョブ "${id}" に対して「${label}」を実行しますか？`,
        label,
        danger,
      );
      if (!ok) return;
    }
    setBusy(true);
    try {
      const res = await apiFetch<{ duration_ms?: number }>(
        `/api/jobs/${encodeURIComponent(id)}/${act}`,
        { method: "POST" },
      );
      app.toast(
        `${label} 完了${res.duration_ms !== undefined ? ` (${fmtDuration(res.duration_ms)})` : ""}`,
        "ok",
      );
      if (act === "discard-draft" && isDraftOnly) {
        navigate("/jobs");
      } else {
        app.triggerRefresh();
      }
    } catch (err) {
      app.toast(`${label} 失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusy(false);
    }
  };

  const deleteJob = async () => {
    const id = props.jobID;
    const ok = await app.confirm(
      "ジョブ削除",
      `ジョブ "${id}" のディレクトリとスクリプトを完全に削除します。よろしいですか？`,
      "削除する",
      true,
    );
    if (!ok) return;
    setBusy(true);
    try {
      await apiFetch(`/api/jobs/${encodeURIComponent(id)}`, { method: "DELETE" });
      app.toast(`ジョブ ${id} を削除しました`, "ok");
      navigate("/jobs");
    } catch (err) {
      app.toast(`削除失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <Show
        when={!loading() || data() !== null}
        fallback={<div class="loading-box">読み込み中…</div>}
      >
        <Show when={data()}>
          {(d) => {
            const snap = () => d().snapshot;
            const meta = () => snap().meta;
            const hasMeta = () => snap().has_meta;
            const hasDraft = () => snap().has_draft_meta || snap().has_draft_script;

            const draftDiffs = (): ApprovalFileDiff[] => {
              const s = snap();
              const out: ApprovalFileDiff[] = [];
              if (s.has_draft_meta && s.draft_meta) {
                out.push({
                  path: "meta.json",
                  language: "json",
                  status: s.has_meta ? "modified" : "added",
                  old_text: s.has_meta ? fmtJSON(s.meta) : "",
                  new_text: fmtJSON(s.draft_meta),
                });
              }
              if (s.has_draft_script) {
                out.push({
                  path: "script.py",
                  language: "python",
                  status: s.has_script ? "modified" : "added",
                  old_text: s.has_script ? (s.script ?? "") : "",
                  new_text: s.draft_script ?? "",
                });
              }
              return out;
            };

            return (
              <>
                <div class="toolbar">
                  <a href="#/jobs" class="btn btn-secondary btn-sm">
                    ← ジョブ一覧
                  </a>
                  <div class="actions-row" style={{ "margin-left": "auto" }}>
                    <Show when={hasMeta()}>
                      <button
                        type="button"
                        class="btn btn-primary btn-sm"
                        disabled={snap().is_running || busy()}
                        onClick={() => void postAction("run", "手動実行")}
                      >
                        ▶ 今すぐ実行
                      </button>
                      <Show when={meta().status === "active"}>
                        <button
                          type="button"
                          class="btn btn-warn btn-sm"
                          disabled={busy()}
                          onClick={() => void postAction("pause", "一時停止")}
                        >
                          一時停止
                        </button>
                      </Show>
                      <Show when={meta().status === "paused" || meta().status === "broken"}>
                        <button
                          type="button"
                          class="btn btn-ok btn-sm"
                          disabled={busy()}
                          onClick={() => void postAction("resume", "再開")}
                        >
                          再開
                        </button>
                      </Show>
                      <Show when={snap().has_prev}>
                        <button
                          type="button"
                          class="btn btn-secondary btn-sm"
                          disabled={busy()}
                          onClick={() => void postAction("rollback", "ロールバック", true)}
                        >
                          ロールバック
                        </button>
                      </Show>
                    </Show>
                    <Show when={hasDraft()}>
                      <button
                        type="button"
                        class="btn btn-secondary btn-sm"
                        disabled={busy()}
                        onClick={() => void postAction("discard-draft", "下書き破棄", true)}
                      >
                        下書き破棄
                      </button>
                    </Show>
                    <Show when={hasMeta() && meta().status !== "archived"}>
                      <button
                        type="button"
                        class="btn btn-secondary btn-sm"
                        disabled={busy()}
                        onClick={() => void postAction("archive", "アーカイブ", true)}
                      >
                        アーカイブ
                      </button>
                    </Show>
                    <button
                      type="button"
                      class="btn btn-danger btn-sm"
                      disabled={busy()}
                      onClick={() => void deleteJob()}
                    >
                      削除
                    </button>
                  </div>
                </div>

                <Show when={!hasMeta()}>
                  <div class="info-banner">
                    <span>
                      このジョブは<strong>新規作成の下書き（未承認）</strong>です。本番ファイル (
                      <code>meta.json</code> / <code>script.py</code>)
                      はまだ作成されていません。
                    </span>
                    <a href="#/approvals" class="btn btn-secondary btn-sm">
                      承認リクエストを確認 →
                    </a>
                  </div>
                </Show>

                <div class="card" style={{ "margin-bottom": "16px" }}>
                  <div class="kv-grid">
                    <div>
                      <div class="kv-label">名前</div>
                      <div class="kv-val">{meta().name || meta().id}</div>
                    </div>
                    <div>
                      <div class="kv-label">状態</div>
                      <div class="kv-val">
                        <StatusBadge value={meta().status} />{" "}
                        <Show when={snap().is_running}>
                          <span class="badge badge-accent">実行中</span>{" "}
                        </Show>
                        <Show
                          when={hasMeta()}
                          fallback={<span class="badge badge-warn">新規Draft</span>}
                        >
                          <Show when={hasDraft()}>
                            <span class="badge badge-warn">Draft有</span>
                          </Show>
                        </Show>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">連続失敗 / 上限</div>
                      <div class="kv-val mono">
                        {meta().state?.consecutive_failures || 0} /{" "}
                        {meta().max_consecutive_failures || 3}
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">タイムアウト / Model</div>
                      <div class="kv-val mono">
                        {meta().timeout_seconds || 60}s · {meta().model_profile || "(default)"}
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">最終実行</div>
                      <div class="kv-val mono">
                        {meta().state?.last_run_at ? fmtTime(meta().state.last_run_at) : "—"}
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">次回予定</div>
                      <div class="kv-val mono">
                        {meta().state?.next_run_at ? fmtTime(meta().state.next_run_at) : "—"}
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">許可チャンネル / 許可ツール / 許可シグナル</div>
                      <div class="kv-val mono">
                        {(meta().allowed_channels?.length ?? 0) > 0
                          ? meta().allowed_channels!.join(", ")
                          : "(既定)"}
                        {" · "}
                        <Show
                          when={(meta().allowed_tools?.length ?? 0) > 0}
                          fallback={<span>ツールなし</span>}
                        >
                          <For each={meta().allowed_tools}>
                            {(tid) => (
                              <>
                                <a
                                  href={`#/tools/${encodeURIComponent(tid)}`}
                                  class="badge badge-accent"
                                >
                                  {tid}
                                </a>{" "}
                              </>
                            )}
                          </For>
                        </Show>
                        {" · "}
                        <Show
                          when={(meta().allowed_events?.length ?? 0) > 0}
                          fallback={<span>シグナルなし</span>}
                        >
                          <For each={meta().allowed_events}>
                            {(ev) => <span class="badge badge-accent">{ev}</span>}
                          </For>
                        </Show>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">データストア / EnvKeys</div>
                      <div class="kv-val mono">
                        <Show
                          when={(meta().stores?.length ?? 0) > 0}
                          fallback={<span>ストアなし</span>}
                        >
                          <For each={meta().stores}>
                            {(st) => (
                              <>
                                <a
                                  href={`#/stores/${encodeURIComponent(st.name)}`}
                                  class={[
                                    "badge",
                                    st.mode === "rw" ? "badge-warn" : "badge-accent",
                                  ]}
                                >
                                  {st.name}:{st.mode}
                                </a>{" "}
                              </>
                            )}
                          </For>
                        </Show>
                        {" · "}
                        {(meta().env_keys?.length ?? 0) > 0
                          ? meta().env_keys!.join(", ")
                          : "envなし"}
                      </div>
                    </div>
                  </div>
                  <Show when={meta().description}>
                    <p class="muted" style={{ margin: "12px 0 0" }}>
                      {meta().description}
                    </p>
                  </Show>
                </div>

                <div class="tabs">
                  <Show when={hasDraft()}>
                    <button
                      type="button"
                      class={["tab", { active: activeTab() === "draft" }]}
                      onClick={() => setActiveTab("draft")}
                    >
                      下書き (Draft)
                    </button>
                  </Show>
                  <button
                    type="button"
                    class={["tab", { active: activeTab() === "runs" }]}
                    onClick={() => setActiveTab("runs")}
                  >
                    実行履歴 ({d().recent_runs?.length ?? 0})
                  </button>
                  <button
                    type="button"
                    class={["tab", { active: activeTab() === "script" }]}
                    onClick={() => setActiveTab("script")}
                  >
                    script.py
                  </button>
                  <button
                    type="button"
                    class={["tab", { active: activeTab() === "meta" }]}
                    onClick={() => setActiveTab("meta")}
                  >
                    meta.json
                  </button>
                  <button
                    type="button"
                    class={["tab", { active: activeTab() === "log" }]}
                    onClick={() => setActiveTab("log")}
                  >
                    last_run.log
                  </button>
                  <button
                    type="button"
                    class={["tab", { active: activeTab() === "traces" }]}
                    onClick={() => setActiveTab("traces")}
                  >
                    関連トレース ({d().recent_traces?.length ?? 0})
                  </button>
                </div>

                <Switch>
                  <Match when={activeTab() === "runs"}>
                    <div class="card">
                      <div class="table-wrap">
                        <table>
                          <thead>
                            <tr>
                              <th>ID / 日時</th>
                              <th>Trigger</th>
                              <th>Exit</th>
                              <th>通知</th>
                              <th>時間</th>
                              <th>エラー概要</th>
                            </tr>
                          </thead>
                          <tbody>
                            <For
                              each={d().recent_runs || []}
                              fallback={
                                <tr>
                                  <td colspan={6} class="empty-box">
                                    実行履歴はありません
                                  </td>
                                </tr>
                              }
                            >
                              {(r) => (
                                <tr>
                                  <td class="mono">
                                    #{r.id} · {fmtTime(r.ran_at)}
                                  </td>
                                  <td>
                                    <span class="badge">{r.trigger_type}</span>
                                  </td>
                                  <td>
                                    <Show
                                      when={r.exit_code === 0}
                                      fallback={
                                        <span class="badge badge-danger">{r.exit_code}</span>
                                      }
                                    >
                                      <span class="badge badge-ok">0</span>
                                    </Show>
                                  </td>
                                  <td>
                                    <Show when={r.notified} fallback="—">
                                      <StatusBadge value={r.priority || "ok"} /> 通知済
                                    </Show>
                                  </td>
                                  <td class="mono">{fmtDuration(r.duration_ms)}</td>
                                  <td
                                    class={r.error_summary ? "text-danger" : "dim"}
                                    style={{ "white-space": "pre-wrap" }}
                                  >
                                    {r.error_summary || "—"}
                                  </td>
                                </tr>
                              )}
                            </For>
                          </tbody>
                        </table>
                      </div>
                    </div>
                  </Match>

                  <Match when={activeTab() === "script"}>
                    <div class="card">
                      <div class="card-header">
                        <h3 class="card-title">script.py</h3>
                        <Show when={snap().has_script}>
                          <button
                            type="button"
                            class="btn btn-secondary btn-sm"
                            onClick={() => void app.copyText(snap().script || "")}
                          >
                            Copy
                          </button>
                        </Show>
                      </div>
                      <CodeBlock
                        code={snap().has_script ? snap().script : ""}
                        language="python"
                        tall
                        emptyText={
                          hasMeta()
                            ? "(script.py は存在しません)"
                            : "(本番の script.py はまだ作成されていません — 下書きタブで script.draft.py を確認できます)"
                        }
                      />
                    </div>
                  </Match>

                  <Match when={activeTab() === "draft"}>
                    <div class="toolbar">
                      <div class="segmented">
                        <button
                          type="button"
                          class={{ active: draftMode() === "diff" }}
                          onClick={() => setDraftMode("diff")}
                        >
                          差分 (git diff)
                        </button>
                        <button
                          type="button"
                          class={{ active: draftMode() === "full" }}
                          onClick={() => setDraftMode("full")}
                        >
                          下書きファイル全文
                        </button>
                      </div>
                    </div>

                    <Show
                      when={draftMode() === "full"}
                      fallback={<DiffFileList diffs={draftDiffs()} />}
                    >
                      <div class="grid grid-2">
                        <div class="card">
                          <div class="card-header">
                            <h3 class="card-title">script.draft.py</h3>
                            <Show when={snap().has_draft_script}>
                              <button
                                type="button"
                                class="btn btn-secondary btn-sm"
                                onClick={() => void app.copyText(snap().draft_script || "")}
                              >
                                Copy
                              </button>
                            </Show>
                          </div>
                          <CodeBlock
                            code={snap().has_draft_script ? snap().draft_script : ""}
                            language="python"
                            tall
                            emptyText="(変更なし)"
                          />
                        </div>
                        <div class="card">
                          <div class="card-header">
                            <h3 class="card-title">meta.draft.json</h3>
                            <Show when={snap().has_draft_meta}>
                              <button
                                type="button"
                                class="btn btn-secondary btn-sm"
                                onClick={() => void app.copyText(fmtJSON(snap().draft_meta))}
                              >
                                Copy
                              </button>
                            </Show>
                          </div>
                          <CodeBlock
                            code={snap().has_draft_meta ? fmtJSON(snap().draft_meta) : ""}
                            language="json"
                            tall
                            emptyText="(変更なし)"
                          />
                        </div>
                      </div>
                    </Show>
                  </Match>

                  <Match when={activeTab() === "log"}>
                    <div class="card">
                      <div class="card-header">
                        <h3 class="card-title">last_run.log</h3>
                        <Show when={snap().has_last_run_log}>
                          <button
                            type="button"
                            class="btn btn-secondary btn-sm"
                            onClick={() => void app.copyText(snap().last_run_log || "")}
                          >
                            Copy
                          </button>
                        </Show>
                      </div>
                      <pre class="code-block tall">
                        {snap().has_last_run_log
                          ? snap().last_run_log
                          : "(last_run.log はまだありません)"}
                      </pre>
                    </div>
                  </Match>

                  <Match when={activeTab() === "meta"}>
                    <div class="card">
                      <div class="card-header">
                        <h3 class="card-title">meta.json</h3>
                        <Show when={hasMeta()}>
                          <button
                            type="button"
                            class="btn btn-secondary btn-sm"
                            onClick={() => void app.copyText(fmtJSON(meta()))}
                          >
                            Copy
                          </button>
                        </Show>
                      </div>
                      <CodeBlock
                        code={hasMeta() ? fmtJSON(meta()) : ""}
                        language="json"
                        tall
                        emptyText="(本番の meta.json はまだ作成されていません — 下書きタブで meta.draft.json を確認できます)"
                      />
                    </div>
                  </Match>

                  <Match when={activeTab() === "traces"}>
                    <div class="card">
                      <div class="table-wrap">
                        <table>
                          <thead>
                            <tr>
                              <th>ID / 日時</th>
                              <th>Mode</th>
                              <th>Model</th>
                              <th>LLM / Tool</th>
                              <th>Tokens</th>
                              <th>結果</th>
                              <th>時間</th>
                            </tr>
                          </thead>
                          <tbody>
                            <For
                              each={d().recent_traces || []}
                              fallback={
                                <tr>
                                  <td colspan={7} class="empty-box">
                                    このジョブの Agent トレースはありません
                                  </td>
                                </tr>
                              }
                            >
                              {(t) => (
                                <tr class="clickable" onClick={() => navigate(`/traces/${t.id}`)}>
                                  <td class="mono">
                                    #{t.id} · {fmtShortTime(t.created_at)}
                                  </td>
                                  <td>
                                    <StatusBadge value={t.mode} />
                                  </td>
                                  <td class="mono">{t.model}</td>
                                  <td class="mono">
                                    {t.llm_calls} / {t.tool_calls}
                                  </td>
                                  <td class="mono">{fmtNum(t.total_tokens)}</td>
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
                  </Match>
                </Switch>
              </>
            );
          }}
        </Show>
      </Show>
    </>
  );
}
