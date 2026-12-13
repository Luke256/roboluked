import { For, Show, createEffect, createMemo, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ToolListItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";

const TOOL_STATUS_TABS = ["all", "active", "disabled", "draft"] as const;

export function ToolsPage() {
  const app = useContext(AppContext);
  const [tools, setTools] = createSignal<ToolListItem[]>([]);
  const [statusFilter, setStatusFilter] = createSignal<string>("all");
  const [busyID, setBusyID] = createSignal<string | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("カスタムツール管理", "LLM から呼び出せるカスタム Python ツール一覧");
  });

  createEffect(
    () => app.refreshTick(),
    () => {
      let cancelled = false;
      setLoading((prev) => (tools().length === 0 ? true : prev));
      setError(null);
      apiFetch<{ tools: ToolListItem[] }>("/api/tools")
        .then((res) => {
          if (!cancelled) setTools(res.tools || []);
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

  const counts = createMemo(() => {
    const map: Record<string, number> = { all: tools().length };
    for (const t of tools()) {
      map[t.status] = (map[t.status] || 0) + 1;
    }
    return map;
  });

  const filtered = createMemo(() => {
    const f = statusFilter();
    return f === "all" ? tools() : tools().filter((t) => t.status === f);
  });

  const toggle = async (id: string, act: "enable" | "disable") => {
    setBusyID(id);
    try {
      await apiFetch(`/api/tools/${encodeURIComponent(id)}/${act}`, { method: "POST" });
      app.toast(`ツール ${id}: ${act} 完了`, "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`操作失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusyID(null);
    }
  };

  return (
    <>
      <div class="tabs">
        <For each={TOOL_STATUS_TABS}>
          {(st) => (
            <button
              type="button"
              class={["tab", { active: statusFilter() === st }]}
              onClick={() => setStatusFilter(st)}
            >
              {st === "all" ? "すべて" : st} ({counts()[st] || 0})
            </button>
          )}
        </For>
      </div>

      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <div class="card">
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Tool ID / 関数名</th>
                <th>状態</th>
                <th>説明</th>
                <th>添付 / ストア / Env</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <Show
                when={!loading()}
                fallback={
                  <tr>
                    <td colspan={5} class="loading-box">
                      読み込み中…
                    </td>
                  </tr>
                }
              >
                <For
                  each={filtered()}
                  fallback={
                    <tr>
                      <td colspan={5} class="empty-box">
                        該当するカスタムツールはありません
                      </td>
                    </tr>
                  }
                >
                  {(t) => (
                    <tr>
                      <td>
                        <a href={`#/tools/${encodeURIComponent(t.id)}`} class="mono">
                          <strong>{t.id}</strong>
                        </a>{" "}
                        <Show
                          when={t.has_meta}
                          fallback={<span class="badge badge-warn">新規Draft</span>}
                        >
                          <Show when={t.has_draft}>
                            <span class="badge badge-warn">draft有</span>
                          </Show>
                        </Show>
                        <div class="mono dim" style={{ "font-size": "11px" }}>
                          {t.function_name}
                        </div>
                      </td>
                      <td>
                        <StatusBadge value={t.status} />
                      </td>
                      <td style={{ "max-width": "340px" }}>{t.description || t.name || "—"}</td>
                      <td class="mono" style={{ "font-size": "12px" }}>
                        <Show when={t.accepts_attachments}>
                          <span class="badge badge-accent">attachments</span>{" "}
                        </Show>
                        <For each={t.stores || []}>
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
                        <For each={t.env_keys || []}>
                          {(k) => (
                            <>
                              <span class="badge">{k}</span>{" "}
                            </>
                          )}
                        </For>
                        <For each={t.referenced_by_jobs || []}>
                          {(ref) => (
                            <>
                              <a
                                href={`#/jobs/${encodeURIComponent(ref.job_id)}`}
                                class={["badge", ref.draft ? "badge-warn" : ""]}
                              >
                                job:{ref.job_id}
                                {ref.draft ? "(draft)" : ""}
                              </a>{" "}
                            </>
                          )}
                        </For>
                      </td>
                      <td>
                        <div class="actions-row">
                          <Show when={t.has_meta}>
                            <Show when={t.status === "active"}>
                              <button
                                type="button"
                                class="btn btn-warn btn-sm"
                                disabled={busyID() === t.id}
                                onClick={() => void toggle(t.id, "disable")}
                              >
                                無効化
                              </button>
                            </Show>
                            <Show when={t.status === "disabled"}>
                              <button
                                type="button"
                                class="btn btn-ok btn-sm"
                                disabled={busyID() === t.id}
                                onClick={() => void toggle(t.id, "enable")}
                              >
                                有効化
                              </button>
                            </Show>
                          </Show>
                          <a
                            href={`#/tools/${encodeURIComponent(t.id)}`}
                            class="btn btn-ghost btn-sm"
                          >
                            詳細
                          </a>
                        </div>
                      </td>
                    </tr>
                  )}
                </For>
              </Show>
            </tbody>
          </table>
        </div>
      </div>
    </>
  );
}
