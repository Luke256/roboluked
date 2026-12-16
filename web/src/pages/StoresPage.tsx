import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { StoreSummary } from "../api/types.ts";
import { AppContext } from "../lib/appState.tsx";
import { fmtBytes, fmtShortTime } from "../lib/format.ts";

export function StoresPage() {
  const app = useContext(AppContext);
  const [stores, setStores] = createSignal<StoreSummary[]>([]);
  const [busyName, setBusyName] = createSignal<string | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader(
      "データストア管理",
      "ジョブ・カスタムツール・Agent が共有する名前付き SQLite ストア一覧",
    );
  });

  createEffect(
    () => app.refreshTick(),
    () => {
      let cancelled = false;
      setLoading((prev) => (stores().length === 0 ? true : prev));
      setError(null);
      apiFetch<{ stores: StoreSummary[] }>("/api/stores")
        .then((res) => {
          if (!cancelled) setStores(res.stores || []);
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

  const deleteStore = async (st: StoreSummary) => {
    const hasRefs = (st.referenced_by?.length ?? 0) > 0;
    const msg = hasRefs
      ? `ストア "${st.name}" は ${st.referenced_by.length} 件のジョブ/ツールから参照されています。強制削除しますか？（data.db は完全に削除されます）`
      : `ストア "${st.name}" の SQLite ファイル (data.db) を完全に削除しますか？`;
    const ok = await app.confirm("データストア削除", msg, hasRefs ? "強制削除" : "削除する", true);
    if (!ok) return;

    setBusyName(st.name);
    try {
      const qs = hasRefs ? "?force=true" : "";
      await apiFetch(`/api/stores/${encodeURIComponent(st.name)}${qs}`, { method: "DELETE" });
      app.toast(`ストア ${st.name} を削除しました`, "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`削除失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusyName(null);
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
                <th>Store 名 / 説明</th>
                <th>テーブル</th>
                <th>サイズ / 更新</th>
                <th>参照元 (Jobs / Tools)</th>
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
                  each={stores()}
                  fallback={
                    <tr>
                      <td colspan={5} class="empty-box">
                        データストアはまだありません
                      </td>
                    </tr>
                  }
                >
                  {(st) => (
                    <tr>
                      <td>
                        <a href={`#/stores/${encodeURIComponent(st.name)}`} class="mono">
                          <strong>{st.name}</strong>
                        </a>{" "}
                        <Show when={!st.exists}>
                          <span class="badge badge-warn">未初期化</span>
                        </Show>
                        <Show when={st.description}>
                          <div class="muted store-desc-clamp" title={st.description}>
                            {st.description}
                          </div>
                        </Show>
                      </td>
                      <td class="mono" style={{ "font-size": "12px", "max-width": "280px" }}>
                        <Show
                          when={(st.tables?.length ?? 0) > 0}
                          fallback={<span class="dim">—</span>}
                        >
                          <div class="badge-list">
                            <For each={st.tables.slice(0, 6)}>
                              {(tbl) => <span class="badge">{tbl}</span>}
                            </For>
                            <Show when={st.tables.length > 6}>
                              <span class="badge">+{st.tables.length - 6}</span>
                            </Show>
                          </div>
                        </Show>
                      </td>
                      <td class="mono" style={{ "font-size": "12px", "white-space": "nowrap" }}>
                        <div>{st.exists ? fmtBytes(st.size_bytes) : "—"}</div>
                        <div class="dim">{st.updated_at ? fmtShortTime(st.updated_at) : "—"}</div>
                      </td>
                      <td class="mono" style={{ "font-size": "12px", "max-width": "320px" }}>
                        <Show
                          when={(st.referenced_by?.length ?? 0) > 0}
                          fallback={<span class="dim">参照なし</span>}
                        >
                          <div class="badge-list">
                            <For each={st.referenced_by}>
                              {(ref) => (
                                <a
                                  href={
                                    ref.kind === "job"
                                      ? `#/jobs/${encodeURIComponent(ref.id)}`
                                      : `#/tools/${encodeURIComponent(ref.id)}`
                                  }
                                  class="store-ref-chip"
                                >
                                  <span>
                                    {ref.kind}:{ref.id}
                                  </span>
                                  <span
                                    class={[
                                      "store-ref-mode",
                                      ref.mode === "rw" ? "mode-rw" : "mode-ro",
                                    ]}
                                  >
                                    {ref.mode}
                                  </span>
                                </a>
                              )}
                            </For>
                          </div>
                        </Show>
                      </td>
                      <td style={{ "white-space": "nowrap" }}>
                        <div class="actions-row" style={{ "flex-wrap": "nowrap" }}>
                          <a
                            href={`#/stores/${encodeURIComponent(st.name)}`}
                            class="btn btn-ghost btn-sm"
                          >
                            詳細
                          </a>
                          <button
                            type="button"
                            class="btn btn-danger btn-sm"
                            disabled={busyName() === st.name}
                            onClick={() => void deleteStore(st)}
                          >
                            削除
                          </button>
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
