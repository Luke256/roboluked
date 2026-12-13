import { For, Show, createEffect, createMemo, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { JobListItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtDuration, fmtShortTime } from "../lib/format.ts";

const JOB_STATUS_TABS = ["all", "active", "paused", "broken", "draft", "archived"] as const;

export function JobsPage() {
  const app = useContext(AppContext);
  const [jobs, setJobs] = createSignal<JobListItem[]>([]);
  const [statusFilter, setStatusFilter] = createSignal<string>("all");
  const [busyID, setBusyID] = createSignal<string | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("ジョブ管理", "登録済みジョブの状態確認・手動実行・一時停止・ロールバック");
  });

  createEffect(
    () => app.refreshTick(),
    () => {
      let cancelled = false;
      setLoading((prev) => (jobs().length === 0 ? true : prev));
      setError(null);
      apiFetch<{ jobs: JobListItem[] }>("/api/jobs")
        .then((res) => {
          if (!cancelled) setJobs(res.jobs || []);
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
    const map: Record<string, number> = { all: jobs().length };
    for (const j of jobs()) {
      map[j.status] = (map[j.status] || 0) + 1;
    }
    return map;
  });

  const filtered = createMemo(() => {
    const f = statusFilter();
    return f === "all" ? jobs() : jobs().filter((j) => j.status === f);
  });

  const runAction = async (id: string, act: "run" | "pause" | "resume") => {
    setBusyID(id);
    try {
      const res = await apiFetch<{ duration_ms?: number }>(
        `/api/jobs/${encodeURIComponent(id)}/${act}`,
        { method: "POST" },
      );
      if (act === "run") {
        app.toast(`ジョブ ${id} を実行しました (${fmtDuration(res.duration_ms)})`, "ok");
      } else {
        app.toast(`ジョブ ${id}: ${act} 完了`, "ok");
      }
      app.triggerRefresh();
    } catch (err) {
      app.toast(`操作失敗 (${id}): ${err instanceof Error ? err.message : String(err)}`, "danger");
    } finally {
      setBusyID(null);
    }
  };

  return (
    <>
      <div class="tabs">
        <For each={JOB_STATUS_TABS}>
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
                <th>Job ID / 名前</th>
                <th>状態</th>
                <th>トリガー</th>
                <th>直近の実行</th>
                <th>次回予定</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <Show
                when={!loading()}
                fallback={
                  <tr>
                    <td colspan={6} class="loading-box">
                      読み込み中…
                    </td>
                  </tr>
                }
              >
                <For
                  each={filtered()}
                  fallback={
                    <tr>
                      <td colspan={6} class="empty-box">
                        該当するジョブはありません
                      </td>
                    </tr>
                  }
                >
                  {(j) => (
                    <tr>
                      <td>
                        <a href={`#/jobs/${encodeURIComponent(j.id)}`} class="mono">
                          <strong>{j.id}</strong>
                        </a>{" "}
                        <Show when={j.is_running}>
                          <span class="badge badge-accent">実行中</span>{" "}
                        </Show>
                        <Show
                          when={j.has_meta}
                          fallback={<span class="badge badge-warn">新規Draft</span>}
                        >
                          <Show when={j.has_draft}>
                            <span class="badge badge-warn">draft有</span>
                          </Show>
                        </Show>
                        <div class="muted" style={{ "font-size": "12px" }}>
                          {j.name || ""}
                          {j.description ? ` — ${j.description.slice(0, 70)}` : ""}
                        </div>
                      </td>
                      <td>
                        <StatusBadge value={j.status} />
                        <Show when={j.consecutive_failures > 0}>
                          <div
                            class="text-danger mono"
                            style={{ "font-size": "11px", "margin-top": "3px" }}
                          >
                            連続失敗 {j.consecutive_failures}
                          </div>
                        </Show>
                      </td>
                      <td class="mono" style={{ "font-size": "12px" }}>
                        {j.triggers_summary || "—"}
                        <Show when={(j.allowed_channels?.length ?? 0) > 0}>
                          <div class="dim">ch: {j.allowed_channels!.join(", ")}</div>
                        </Show>
                        <Show when={(j.allowed_tools?.length ?? 0) > 0}>
                          <div class="dim">tools: {j.allowed_tools!.join(", ")}</div>
                        </Show>
                      </td>
                      <td class="mono" style={{ "font-size": "12px", "white-space": "nowrap" }}>
                        <Show when={j.latest_run} fallback={<span class="dim">未実行</span>}>
                          {(lr) => (
                            <>
                              <div>
                                <Show
                                  when={lr().exit_code === 0}
                                  fallback={<span class="text-danger">exit {lr().exit_code}</span>}
                                >
                                  <span class="text-ok">exit 0</span>
                                </Show>
                                {" · "}
                                {fmtDuration(lr().duration_ms)}
                              </div>
                              <div class="dim">{fmtShortTime(lr().ran_at)}</div>
                            </>
                          )}
                        </Show>
                      </td>
                      <td class="mono" style={{ "font-size": "12px", "white-space": "nowrap" }}>
                        {j.next_run_at ? fmtShortTime(j.next_run_at) : "—"}
                      </td>
                      <td>
                        <div class="actions-row">
                          <Show when={j.has_meta}>
                            <button
                              type="button"
                              class="btn btn-primary btn-sm"
                              disabled={j.is_running || busyID() === j.id}
                              onClick={() => void runAction(j.id, "run")}
                            >
                              ▶ 実行
                            </button>
                            <Show when={j.status === "active"}>
                              <button
                                type="button"
                                class="btn btn-secondary btn-sm"
                                disabled={busyID() === j.id}
                                onClick={() => void runAction(j.id, "pause")}
                              >
                                一時停止
                              </button>
                            </Show>
                            <Show when={j.status === "paused" || j.status === "broken"}>
                              <button
                                type="button"
                                class="btn btn-ok btn-sm"
                                disabled={busyID() === j.id}
                                onClick={() => void runAction(j.id, "resume")}
                              >
                                再開
                              </button>
                            </Show>
                          </Show>
                          <a
                            href={`#/jobs/${encodeURIComponent(j.id)}`}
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
