import { For, Show, createEffect, createSignal, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ToolDetailResponse } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtJSON } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

export function ToolDetailPage(props: { toolID: string }) {
  const app = useContext(AppContext);
  const [data, setData] = createSignal<ToolDetailResponse | null>(null);
  const [busy, setBusy] = createSignal(false);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  createEffect(
    () => ({ id: props.toolID, tick: app.refreshTick() }),
    ({ id }) => {
      app.setPageHeader(`Tool: ${id}`, "カスタムツールのスキーマ・コード・直近ログ");
      let cancelled = false;
      setLoading((prev) => (data() === null ? true : prev));
      setError(null);
      apiFetch<ToolDetailResponse>(`/api/tools/${encodeURIComponent(id)}`)
        .then((res) => {
          if (!cancelled) setData(res);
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

  const postAction = async (act: string, label: string, needConfirm = false) => {
    const id = props.toolID;
    if (needConfirm) {
      const ok = await app.confirm(
        `${label}の確認`,
        `ツール "${id}" に対して「${label}」を実行しますか？`,
        label,
      );
      if (!ok) return;
    }
    setBusy(true);
    try {
      await apiFetch(`/api/tools/${encodeURIComponent(id)}/${act}`, { method: "POST" });
      app.toast(`${label} 完了`, "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`${label} 失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusy(false);
    }
  };

  const deleteTool = async () => {
    const id = props.toolID;
    const ok = await app.confirm(
      "ツール削除",
      `カスタムツール "${id}" を完全に削除しますか？`,
      "削除する",
      true,
    );
    if (!ok) return;
    setBusy(true);
    try {
      await apiFetch(`/api/tools/${encodeURIComponent(id)}`, { method: "DELETE" });
      app.toast(`ツール ${id} を削除しました`, "ok");
      navigate("/tools");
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
            const hasDraft = () => snap().has_draft_meta || snap().has_draft_script;

            return (
              <>
                <div class="toolbar">
                  <a href="#/tools" class="btn btn-secondary btn-sm">
                    ← ツール一覧
                  </a>
                  <div class="actions-row" style={{ "margin-left": "auto" }}>
                    <Show when={meta().status === "active"}>
                      <button
                        type="button"
                        class="btn btn-warn btn-sm"
                        disabled={busy()}
                        onClick={() => void postAction("disable", "無効化")}
                      >
                        無効化
                      </button>
                    </Show>
                    <Show when={meta().status === "disabled"}>
                      <button
                        type="button"
                        class="btn btn-ok btn-sm"
                        disabled={busy()}
                        onClick={() => void postAction("enable", "有効化")}
                      >
                        有効化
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
                    <button
                      type="button"
                      class="btn btn-danger btn-sm"
                      disabled={busy()}
                      onClick={() => void deleteTool()}
                    >
                      削除
                    </button>
                  </div>
                </div>

                <div class="card" style={{ "margin-bottom": "16px" }}>
                  <div class="kv-grid">
                    <div>
                      <div class="kv-label">ツール名</div>
                      <div class="kv-val">{meta().name || meta().id}</div>
                    </div>
                    <div>
                      <div class="kv-label">状態</div>
                      <div class="kv-val">
                        <StatusBadge value={meta().status} />{" "}
                        <Show when={hasDraft()}>
                          <span class="badge badge-warn">Draft有</span>
                        </Show>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">添付ファイル受付 / タイムアウト</div>
                      <div class="kv-val mono">
                        {meta().accepts_attachments ? "ON" : "OFF"} · {meta().timeout_seconds || 60}
                        s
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

                <div class="grid grid-2" style={{ "margin-bottom": "16px" }}>
                  <div class="card">
                    <div class="card-header">
                      <h3 class="card-title">script.py</h3>
                      <button
                        type="button"
                        class="btn btn-secondary btn-sm"
                        onClick={() => void app.copyText(snap().script || "")}
                      >
                        Copy
                      </button>
                    </div>
                    <pre class="code-block tall">
                      {snap().has_script ? snap().script : "(なし)"}
                    </pre>
                  </div>
                  <div class="card">
                    <div class="card-header">
                      <h3 class="card-title">Parameters Schema &amp; last_run.log</h3>
                    </div>
                    <div class="step-section-title">
                      <span>Parameters JSON Schema</span>
                    </div>
                    <pre class="code-block" style={{ "margin-bottom": "12px" }}>
                      {fmtJSON(meta().parameters || {})}
                    </pre>
                    <div class="step-section-title">
                      <span>last_run.log</span>
                    </div>
                    <pre class="code-block">
                      {snap().has_last_run_log ? snap().last_run_log : "(なし)"}
                    </pre>
                  </div>
                </div>

                <Show when={hasDraft()}>
                  <div class="card">
                    <div class="card-header">
                      <h3 class="card-title">Draft (未承認の下書き)</h3>
                    </div>
                    <pre class="code-block">
                      {snap().has_draft_script ? snap().draft_script : fmtJSON(snap().draft_meta)}
                    </pre>
                  </div>
                </Show>
              </>
            );
          }}
        </Show>
      </Show>
    </>
  );
}
