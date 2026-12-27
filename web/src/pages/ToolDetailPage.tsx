import { For, Match, Show, Switch, createEffect, createSignal, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ApprovalFileDiff, ToolDetailResponse } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { CodeBlock } from "../components/CodeBlock.tsx";
import { DiffFileList } from "../components/DiffView.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtJSON } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

type ToolTab = "script" | "draft" | "meta" | "schema_log";

export function ToolDetailPage(props: { toolID: string }) {
  const app = useContext(AppContext);
  const [data, setData] = createSignal<ToolDetailResponse | null>(null);
  const [activeTab, setActiveTab] = createSignal<ToolTab>("script");
  const [draftMode, setDraftMode] = createSignal<"diff" | "full">("diff");
  const [initializedForID, setInitializedForID] = createSignal<string>("");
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
          if (cancelled) return;
          setData(res);
          if (initializedForID() !== id) {
            setInitializedForID(id);
            setActiveTab(res.snapshot.has_meta ? "script" : "draft");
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

  const postAction = async (act: string, label: string, needConfirm = false) => {
    const id = props.toolID;
    const isDraftOnly = data()?.snapshot.has_meta === false;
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
      if (act === "discard-draft" && isDraftOnly) {
        navigate("/tools");
      } else {
        app.triggerRefresh();
      }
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
                  <a href="#/tools" class="btn btn-secondary btn-sm">
                    ← ツール一覧
                  </a>
                  <div class="actions-row" style={{ "margin-left": "auto" }}>
                    <Show when={hasMeta()}>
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

                <Show when={!hasMeta()}>
                  <div class="info-banner">
                    <span>
                      このカスタムツールは<strong>新規作成の下書き（未承認）</strong>です。本番ファイル (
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
                      <div class="kv-label">ツール名</div>
                      <div class="kv-val">{meta().name || meta().id}</div>
                    </div>
                    <div>
                      <div class="kv-label">状態</div>
                      <div class="kv-val">
                        <StatusBadge value={meta().status} />{" "}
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
                        <Show when={(meta().allowed_events?.length ?? 0) > 0}>
                          {" · "}
                          <For each={meta().allowed_events}>
                            {(ev) => <span class="badge badge-accent">{ev}</span>}
                          </For>
                        </Show>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">参照中のジョブ</div>
                      <div class="kv-val mono">
                        <Show
                          when={(snap().referenced_by_jobs?.length ?? 0) > 0}
                          fallback={<span>なし</span>}
                        >
                          <For each={snap().referenced_by_jobs}>
                            {(ref) => (
                              <>
                                <a
                                  href={`#/jobs/${encodeURIComponent(ref.job_id)}`}
                                  class={[
                                    "badge",
                                    ref.draft ? "badge-warn" : "badge-accent",
                                  ]}
                                >
                                  {ref.job_id}
                                  {ref.draft ? " (draft)" : ""}
                                </a>{" "}
                              </>
                            )}
                          </For>
                        </Show>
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
                    class={["tab", { active: activeTab() === "schema_log" }]}
                    onClick={() => setActiveTab("schema_log")}
                  >
                    Schema &amp; last_run.log
                  </button>
                </div>

                <Switch>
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

                  <Match when={activeTab() === "schema_log"}>
                    <div class="grid grid-2">
                      <div class="card">
                        <div class="card-header">
                          <h3 class="card-title">Parameters JSON Schema</h3>
                          <button
                            type="button"
                            class="btn btn-secondary btn-sm"
                            onClick={() => void app.copyText(fmtJSON(meta().parameters || {}))}
                          >
                            Copy
                          </button>
                        </div>
                        <CodeBlock
                          code={fmtJSON(meta().parameters || {})}
                          language="json"
                          tall
                        />
                      </div>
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
