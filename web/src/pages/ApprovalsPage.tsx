import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ApprovalItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtJSON, fmtShortTime, fmtTime } from "../lib/format.ts";

const STATUS_TABS = ["all", "pending", "approved", "rejected", "revised"] as const;

export function ApprovalsPage() {
  const app = useContext(AppContext);
  const [statusFilter, setStatusFilter] = createSignal<string>("all");
  const [list, setList] = createSignal<ApprovalItem[]>([]);
  const [busyID, setBusyID] = createSignal<string | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("承認リクエスト", "ジョブ・カスタムツールの下書き昇格承認キューと履歴");
  });

  createEffect(
    () => ({ status: statusFilter(), tick: app.refreshTick() }),
    ({ status }) => {
      let cancelled = false;
      setLoading(true);
      setError(null);
      apiFetch<{ approvals: ApprovalItem[] }>(
        `/api/approvals?status=${encodeURIComponent(status)}&limit=100`,
      )
        .then((res) => {
          if (!cancelled) setList(res.approvals || []);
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

  const approve = async (requestID: string) => {
    const ok = await app.confirm(
      "承認の確認",
      "このリクエストを承認し、本番へ昇格させますか？",
      "承認する",
    );
    if (!ok) return;
    setBusyID(requestID);
    try {
      await apiFetch(`/api/approvals/${encodeURIComponent(requestID)}/approve`, { method: "POST" });
      app.toast("承認して昇格しました", "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`承認失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusyID(null);
    }
  };

  const reject = async (requestID: string) => {
    const ok = await app.confirm(
      "却下の確認",
      "この承認リクエストを却下しますか？",
      "却下する",
      true,
    );
    if (!ok) return;
    setBusyID(requestID);
    try {
      await apiFetch(`/api/approvals/${encodeURIComponent(requestID)}/reject`, { method: "POST" });
      app.toast("リクエストを却下しました", "warn");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`却下失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusyID(null);
    }
  };

  return (
    <>
      <div class="tabs">
        <For each={STATUS_TABS}>
          {(st) => (
            <button
              type="button"
              class={["tab", { active: statusFilter() === st }]}
              onClick={() => setStatusFilter(st)}
            >
              {st === "all" ? "すべて" : st}
            </button>
          )}
        </For>
      </div>

      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <Show when={!loading()} fallback={<div class="loading-box">読み込み中…</div>}>
        <div class="step-list">
          <For
            each={list()}
            fallback={<div class="card empty-box">承認リクエストはありません</div>}
          >
            {(a) => {
              const borderColor =
                a.status === "pending"
                  ? "var(--warn)"
                  : a.status === "approved"
                    ? "var(--ok)"
                    : "var(--border-strong)";
              return (
                <div class="card" style={{ "border-left": `3px solid ${borderColor}` }}>
                  <div class="card-header">
                    <div
                      style={{
                        display: "flex",
                        "flex-wrap": "wrap",
                        "align-items": "center",
                        gap: "8px",
                      }}
                    >
                      <StatusBadge value={a.status} />
                      <span class="badge badge-violet">{a.kind}</span>
                      <a
                        href={`#/${a.kind === "tool" ? "tools" : "jobs"}/${encodeURIComponent(a.target_id)}`}
                        class="mono"
                      >
                        <strong>{a.target_id}</strong>
                      </a>
                      <span class="mono dim" style={{ "font-size": "11px" }}>
                        {a.request_id}
                      </span>
                    </div>
                    <div class="actions-row">
                      <Show
                        when={a.status === "pending"}
                        fallback={
                          <span class="muted mono" style={{ "font-size": "12px" }}>
                            {a.resolved_by || ""} · {fmtShortTime(a.resolved_at)}
                          </span>
                        }
                      >
                        <button
                          type="button"
                          class="btn btn-ok btn-sm"
                          disabled={busyID() === a.request_id}
                          onClick={() => void approve(a.request_id)}
                        >
                          ✓ 承認して昇格
                        </button>
                        <button
                          type="button"
                          class="btn btn-danger btn-sm"
                          disabled={busyID() === a.request_id}
                          onClick={() => void reject(a.request_id)}
                        >
                          ✕ 却下
                        </button>
                      </Show>
                    </div>
                  </div>
                  <div style={{ "margin-bottom": "8px", "white-space": "pre-wrap" }}>
                    {a.summary}
                  </div>
                  <div class="dim mono" style={{ "font-size": "11px", "margin-bottom": "8px" }}>
                    作成: {fmtTime(a.created_at)}
                  </div>
                  <Show when={a.payload !== undefined && a.payload !== null}>
                    <details>
                      <summary
                        style={{
                          cursor: "pointer",
                          "font-size": "12px",
                          color: "var(--text-muted)",
                        }}
                      >
                        ペイロード / 変更詳細を表示
                      </summary>
                      <pre class="code-block" style={{ "margin-top": "8px" }}>
                        {fmtJSON(a.payload)}
                      </pre>
                    </details>
                  </Show>
                </div>
              );
            }}
          </For>
        </div>
      </Show>
    </>
  );
}
