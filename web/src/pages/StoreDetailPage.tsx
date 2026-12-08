import { For, Match, Show, Switch, createEffect, createSignal, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { StoreDetail, StoreTablePreview } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtBytes, fmtNum, fmtTime } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

type StoreTab = "tables" | "schema" | "refs";

const PREVIEW_PAGE_SIZE = 50;

export function StoreDetailPage(props: { storeName: string }) {
  const app = useContext(AppContext);
  const [store, setStore] = createSignal<StoreDetail | null>(null);
  const [activeTab, setActiveTab] = createSignal<StoreTab>("tables");
  const [selectedTable, setSelectedTable] = createSignal<string>("");
  const [previewOffset, setPreviewOffset] = createSignal(0);
  const [preview, setPreview] = createSignal<StoreTablePreview | null>(null);
  const [previewLoading, setPreviewLoading] = createSignal(false);
  const [previewError, setPreviewError] = createSignal<string | null>(null);

  const [descInput, setDescInput] = createSignal("");
  const [savingDesc, setSavingDesc] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  createEffect(
    () => ({ name: props.storeName, tick: app.refreshTick() }),
    ({ name }) => {
      app.setPageHeader(`Store: ${name}`, "スキーマ・テーブル内容プレビュー・参照元ジョブ/ツール");
      let cancelled = false;
      setLoading((prev) => (store() === null ? true : prev));
      setError(null);
      apiFetch<{ store: StoreDetail }>(`/api/stores/${encodeURIComponent(name)}`)
        .then((res) => {
          if (cancelled) return;
          setStore(res.store);
          setDescInput(res.store.description || "");
          const tables = res.store.tables || [];
          const cur = selectedTable();
          if (tables.length === 0) {
            setSelectedTable("");
            setPreview(null);
          } else if (!tables.some((t) => t.name === cur)) {
            setSelectedTable(tables[0]!.name);
            setPreviewOffset(0);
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

  createEffect(
    () => ({
      name: props.storeName,
      table: selectedTable(),
      offset: previewOffset(),
      tick: app.refreshTick(),
    }),
    ({ name, table, offset }) => {
      if (!table) {
        setPreview(null);
        return;
      }
      let cancelled = false;
      setPreviewLoading(true);
      setPreviewError(null);
      apiFetch<StoreTablePreview>(
        `/api/stores/${encodeURIComponent(name)}/tables/${encodeURIComponent(table)}?limit=${PREVIEW_PAGE_SIZE}&offset=${offset}`,
      )
        .then((res) => {
          if (!cancelled) setPreview(res);
        })
        .catch((err: unknown) => {
          if (!cancelled) setPreviewError(err instanceof Error ? err.message : String(err));
        })
        .finally(() => {
          if (!cancelled) setPreviewLoading(false);
        });
      return () => {
        cancelled = true;
      };
    },
  );

  const saveDescription = async () => {
    setSavingDesc(true);
    try {
      await apiFetch(`/api/stores/${encodeURIComponent(props.storeName)}`, {
        method: "PUT",
        body: { description: descInput() },
      });
      app.toast("説明を保存しました", "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`保存失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setSavingDesc(false);
    }
  };

  const deleteStore = async () => {
    const st = store();
    const hasRefs = (st?.referenced_by?.length ?? 0) > 0;
    const msg = hasRefs
      ? `ストア "${props.storeName}" は ${st!.referenced_by.length} 件のジョブ/ツールから参照されています。強制削除しますか？`
      : `ストア "${props.storeName}" の SQLite ファイル (data.db) を完全に削除しますか？`;
    const ok = await app.confirm("データストア削除", msg, hasRefs ? "強制削除" : "削除する", true);
    if (!ok) return;
    setBusy(true);
    try {
      const qs = hasRefs ? "?force=true" : "";
      await apiFetch(`/api/stores/${encodeURIComponent(props.storeName)}${qs}`, {
        method: "DELETE",
      });
      app.toast(`ストア ${props.storeName} を削除しました`, "ok");
      navigate("/stores");
    } catch (err) {
      app.toast(`削除失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusy(false);
    }
  };

  const formatCell = (val: unknown): string => {
    if (val === null || val === undefined) return "NULL";
    if (typeof val === "object") return JSON.stringify(val);
    return String(val);
  };

  return (
    <>
      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <Show
        when={!loading() || store() !== null}
        fallback={<div class="loading-box">読み込み中…</div>}
      >
        <Show when={store()}>
          {(st) => (
            <>
              <div class="toolbar">
                <a href="#/stores" class="btn btn-secondary btn-sm">
                  ← データストア一覧
                </a>
                <div class="actions-row" style={{ "margin-left": "auto" }}>
                  <button
                    type="button"
                    class="btn btn-danger btn-sm"
                    disabled={busy()}
                    onClick={() => void deleteStore()}
                  >
                    削除
                  </button>
                </div>
              </div>

              <div class="card" style={{ "margin-bottom": "16px" }}>
                <div class="kv-grid">
                  <div>
                    <div class="kv-label">Store 名</div>
                    <div class="kv-val mono">
                      {st().name}{" "}
                      <Show when={!st().exists}>
                        <span class="badge badge-warn">未初期化</span>
                      </Show>
                    </div>
                  </div>
                  <div>
                    <div class="kv-label">サイズ</div>
                    <div class="kv-val mono">{st().exists ? fmtBytes(st().size_bytes) : "—"}</div>
                  </div>
                  <div>
                    <div class="kv-label">テーブル / ビュー / インデックス</div>
                    <div class="kv-val mono">
                      {st().tables.length} / {st().views.length} / {st().indexes.length}
                    </div>
                  </div>
                  <div>
                    <div class="kv-label">最終更新</div>
                    <div class="kv-val mono">
                      {st().updated_at ? fmtTime(st().updated_at) : "—"}
                    </div>
                  </div>
                </div>

                <div style={{ "margin-top": "14px", display: "flex", gap: "8px", "align-items": "center" }}>
                  <input
                    type="text"
                    class="input"
                    style={{ flex: "1" }}
                    placeholder="ストアの説明（Agent プロンプトにも表示されます）"
                    value={descInput()}
                    onInput={(e) => setDescInput(e.currentTarget.value)}
                  />
                  <button
                    type="button"
                    class="btn btn-secondary btn-sm"
                    disabled={savingDesc()}
                    onClick={() => void saveDescription()}
                  >
                    説明を保存
                  </button>
                </div>
              </div>

              <div class="tabs">
                <button
                  type="button"
                  class={["tab", { active: activeTab() === "tables" }]}
                  onClick={() => setActiveTab("tables")}
                >
                  テーブル &amp; データ ({st().tables.length})
                </button>
                <button
                  type="button"
                  class={["tab", { active: activeTab() === "schema" }]}
                  onClick={() => setActiveTab("schema")}
                >
                  スキーマ DDL ({st().tables.length + st().views.length + st().indexes.length})
                </button>
                <button
                  type="button"
                  class={["tab", { active: activeTab() === "refs" }]}
                  onClick={() => setActiveTab("refs")}
                >
                  参照元 ({st().referenced_by.length})
                </button>
              </div>

              <Switch>
                <Match when={activeTab() === "tables"}>
                  <Show
                    when={st().tables.length > 0}
                    fallback={
                      <div class="card">
                        <div class="empty-box">テーブルはまだ作成されていません</div>
                      </div>
                    }
                  >
                    <div
                      class="actions-row"
                      style={{ "margin-bottom": "12px", "flex-wrap": "wrap" }}
                    >
                      <For each={st().tables}>
                        {(tbl) => (
                          <button
                            type="button"
                            class={[
                              "btn btn-sm",
                              selectedTable() === tbl.name ? "btn-primary" : "btn-secondary",
                            ]}
                            onClick={() => {
                              setSelectedTable(tbl.name);
                              setPreviewOffset(0);
                            }}
                          >
                            <span class="mono">{tbl.name}</span>{" "}
                            <span class="dim">({fmtNum(tbl.row_count)})</span>
                          </button>
                        )}
                      </For>
                    </div>

                    <Show when={previewError()}>
                      {(msg) => <div class="error-banner">{msg()}</div>}
                    </Show>

                    <div class="card">
                      <div class="card-header">
                        <h3 class="card-title mono">{selectedTable()}</h3>
                        <Show when={preview()}>
                          {(p) => (
                            <div class="actions-row">
                              <span class="muted mono" style={{ "font-size": "12px" }}>
                                {p().offset + 1}–{p().offset + p().row_count} /{" "}
                                {fmtNum(p().total_rows)} 行
                              </span>
                              <button
                                type="button"
                                class="btn btn-secondary btn-sm"
                                disabled={previewOffset() <= 0 || previewLoading()}
                                onClick={() =>
                                  setPreviewOffset((v) => Math.max(0, v - PREVIEW_PAGE_SIZE))
                                }
                              >
                                ← 前へ
                              </button>
                              <button
                                type="button"
                                class="btn btn-secondary btn-sm"
                                disabled={!p().has_more || previewLoading()}
                                onClick={() => setPreviewOffset((v) => v + PREVIEW_PAGE_SIZE)}
                              >
                                次へ →
                              </button>
                            </div>
                          )}
                        </Show>
                      </div>

                      <Show
                        when={!previewLoading() || preview() !== null}
                        fallback={<div class="loading-box">読み込み中…</div>}
                      >
                        <Show when={preview()}>
                          {(p) => (
                            <div class="table-wrap">
                              <table>
                                <thead>
                                  <tr>
                                    <For each={p().columns}>
                                      {(col) => <th class="mono">{col}</th>}
                                    </For>
                                  </tr>
                                </thead>
                                <tbody>
                                  <For
                                    each={p().rows}
                                    fallback={
                                      <tr>
                                        <td
                                          colspan={Math.max(1, p().columns.length)}
                                          class="empty-box"
                                        >
                                          レコードはありません
                                        </td>
                                      </tr>
                                    }
                                  >
                                    {(row) => (
                                      <tr>
                                        <For each={row}>
                                          {(cell) => (
                                            <td
                                              class={["mono", { dim: cell === null }]}
                                              style={{
                                                "font-size": "12px",
                                                "max-width": "320px",
                                                "white-space": "pre-wrap",
                                                "word-break": "break-word",
                                              }}
                                            >
                                              {formatCell(cell)}
                                            </td>
                                          )}
                                        </For>
                                      </tr>
                                    )}
                                  </For>
                                </tbody>
                              </table>
                            </div>
                          )}
                        </Show>
                      </Show>
                    </div>
                  </Show>
                </Match>

                <Match when={activeTab() === "schema"}>
                  <div class="card">
                    <For
                      each={st().tables}
                      fallback={<div class="empty-box">テーブル定義はありません</div>}
                    >
                      {(tbl) => (
                        <div style={{ "margin-bottom": "16px" }}>
                          <div class="step-section-title">
                            <span class="mono">
                              TABLE {tbl.name} ({fmtNum(tbl.row_count)} rows)
                            </span>
                          </div>
                          <pre class="code-block">{tbl.sql}</pre>
                        </div>
                      )}
                    </For>
                    <For each={st().views}>
                      {(v) => (
                        <div style={{ "margin-bottom": "16px" }}>
                          <div class="step-section-title">
                            <span class="mono">VIEW {v.name}</span>
                          </div>
                          <pre class="code-block">{v.sql}</pre>
                        </div>
                      )}
                    </For>
                    <For each={st().indexes}>
                      {(idx) => (
                        <div style={{ "margin-bottom": "16px" }}>
                          <div class="step-section-title">
                            <span class="mono">
                              INDEX {idx.name} (on {idx.table_name})
                            </span>
                          </div>
                          <pre class="code-block">{idx.sql}</pre>
                        </div>
                      )}
                    </For>
                  </div>
                </Match>

                <Match when={activeTab() === "refs"}>
                  <div class="card">
                    <div class="table-wrap">
                      <table>
                        <thead>
                          <tr>
                            <th>種別</th>
                            <th>ID / 名前</th>
                            <th>状態</th>
                            <th>権限</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For
                            each={st().referenced_by}
                            fallback={
                              <tr>
                                <td colspan={4} class="empty-box">
                                  このストアを参照しているジョブ・ツールはありません
                                </td>
                              </tr>
                            }
                          >
                            {(ref) => (
                              <tr>
                                <td>
                                  <span class="badge">{ref.kind}</span>
                                </td>
                                <td>
                                  <a
                                    href={
                                      ref.kind === "job"
                                        ? `#/jobs/${encodeURIComponent(ref.id)}`
                                        : `#/tools/${encodeURIComponent(ref.id)}`
                                    }
                                    class="mono"
                                  >
                                    <strong>{ref.id}</strong>
                                  </a>
                                  <Show when={ref.name}>
                                    <span class="muted"> — {ref.name}</span>
                                  </Show>
                                </td>
                                <td>
                                  <StatusBadge value={ref.status} />
                                </td>
                                <td>
                                  <span
                                    class={[
                                      "badge",
                                      ref.mode === "rw" ? "badge-warn" : "badge-accent",
                                    ]}
                                  >
                                    {ref.mode}
                                  </span>
                                </td>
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
          )}
        </Show>
      </Show>
    </>
  );
}
