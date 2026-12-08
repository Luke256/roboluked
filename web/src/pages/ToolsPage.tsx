import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ToolListItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";

export function ToolsPage() {
  const app = useContext(AppContext);
  const [tools, setTools] = createSignal<ToolListItem[]>([]);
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
                  each={tools()}
                  fallback={
                    <tr>
                      <td colspan={5} class="empty-box">
                        カスタムツールは登録されていません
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
                        <Show when={t.has_draft}>
                          <span class="badge badge-warn">draft有</span>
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
                      </td>
                      <td>
                        <div class="actions-row">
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
