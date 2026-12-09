import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { ApprovalFileDiff, ApprovalItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { CodeBlock } from "../components/CodeBlock.tsx";
import { DiffFileList } from "../components/DiffView.tsx";
import { AppContext } from "../lib/appState.tsx";
import { computeUnifiedDiff } from "../lib/diff.ts";
import { fmtJSON, fmtShortTime, fmtTime } from "../lib/format.ts";

const STATUS_TABS = ["all", "pending", "approved", "rejected", "revised"] as const;

interface ParsedChangeSummary {
  action?: string;
  changed_files?: string[];
  changes?: string[];
  script_preview?: string;
  script_truncated?: boolean;
}

function getChangeSummary(payload: unknown): ParsedChangeSummary | null {
  if (!payload || typeof payload !== "object") return null;
  const obj = payload as Record<string, unknown>;
  const cs = obj.change_summary;
  if (!cs || typeof cs !== "object") return null;
  return cs as ParsedChangeSummary;
}

function summarizeDiffs(diffs: ApprovalFileDiff[]): {
  files: string[];
  additions: number;
  deletions: number;
} {
  let additions = 0;
  let deletions = 0;
  const files: string[] = [];
  for (const d of diffs) {
    files.push(d.path);
    const res = computeUnifiedDiff(d.old_text ?? "", d.new_text ?? "", 0);
    additions += res.additions;
    deletions += res.deletions;
  }
  return { files, additions, deletions };
}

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
              const cs = getChangeSummary(a.payload);
              const diffs = a.diffs && a.diffs.length > 0 ? a.diffs : null;
              const diffStats = diffs ? summarizeDiffs(diffs) : null;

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
                      <Show when={cs?.action === "create"}>
                        <span class="badge badge-ok">新規作成</span>
                      </Show>
                      <Show when={cs?.action === "update"}>
                        <span class="badge badge-accent">更新</span>
                      </Show>
                      <a
                        href={`#/${a.kind === "tool" ? "tools" : "jobs"}/${encodeURIComponent(a.target_id)}`}
                        class="mono"
                        style={{ "overflow-wrap": "anywhere" }}
                      >
                        <strong>{a.target_id}</strong>
                      </a>
                      <span
                        class="mono dim"
                        style={{ "font-size": "11px", "overflow-wrap": "anywhere" }}
                      >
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

                  <div
                    style={{
                      "margin-bottom": "8px",
                      "white-space": "pre-wrap",
                      "overflow-wrap": "anywhere",
                    }}
                  >
                    {a.summary}
                  </div>

                  <Show when={(cs?.changes?.length ?? 0) > 0}>
                    <div class="approval-changes-list">
                      <For each={cs!.changes!}>
                        {(item) => <span class="badge">{item}</span>}
                      </For>
                    </div>
                  </Show>

                  <div class="dim mono" style={{ "font-size": "11px", "margin-bottom": "10px" }}>
                    作成: {fmtTime(a.created_at)}
                  </div>

                  <Show when={diffs}>
                    {(dList) => (
                      <Show
                        when={a.status === "pending"}
                        fallback={
                          <details style={{ "margin-bottom": "10px" }}>
                            <summary
                              style={{
                                cursor: "pointer",
                                "font-size": "12px",
                                color: "var(--text-muted)",
                                display: "flex",
                                "flex-wrap": "wrap",
                                "align-items": "center",
                                gap: "8px",
                                "overflow-wrap": "anywhere",
                              }}
                            >
                              <span>差分を表示 ({diffStats!.files.join(", ")})</span>
                              <span class="mono diff-stat">
                                <Show when={diffStats!.additions > 0}>
                                  <span class="diff-stat-add">+{diffStats!.additions}</span>
                                </Show>
                                <Show when={diffStats!.deletions > 0}>
                                  <span class="diff-stat-del">-{diffStats!.deletions}</span>
                                </Show>
                              </span>
                            </summary>
                            <div style={{ "margin-top": "10px" }}>
                              <DiffFileList diffs={dList()} />
                            </div>
                          </details>
                        }
                      >
                        <div style={{ "margin-bottom": "10px" }}>
                          <DiffFileList diffs={dList()} />
                        </div>
                      </Show>
                    )}
                  </Show>

                  <Show when={!diffs && cs?.script_preview}>
                    <details open={a.status === "pending"} style={{ "margin-bottom": "10px" }}>
                      <summary
                        style={{
                          cursor: "pointer",
                          "font-size": "12px",
                          color: "var(--text-muted)",
                        }}
                      >
                        script.py プレビュー{cs?.script_truncated ? " (一部省略)" : ""}
                      </summary>
                      <div style={{ "margin-top": "8px" }}>
                        <CodeBlock code={cs!.script_preview!} language="python" />
                      </div>
                    </details>
                  </Show>

                  <Show when={a.payload !== undefined && a.payload !== null}>
                    <details>
                      <summary
                        style={{
                          cursor: "pointer",
                          "font-size": "12px",
                          color: "var(--text-muted)",
                        }}
                      >
                        ペイロード JSON を表示
                      </summary>
                      <div style={{ "margin-top": "8px" }}>
                        <CodeBlock code={fmtJSON(a.payload)} language="json" lineNumbers={false} />
                      </div>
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
