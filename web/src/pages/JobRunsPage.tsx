import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { JobRunItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtDuration, fmtShortTime } from "../lib/format.ts";
import { navigate } from "../lib/router.ts";

interface JobRunsResponse {
  runs: JobRunItem[];
  count: number;
  has_more: boolean;
  oldest_id?: number;
}

export function JobRunsPage(props: { initialParams: URLSearchParams }) {
  const app = useContext(AppContext);

  const [jobInput, setJobInput] = createSignal(() => props.initialParams.get("job_id") || "");
  const [jobID, setJobID] = createSignal(() => props.initialParams.get("job_id") || "");
  const [triggerType, setTriggerType] = createSignal(
    () => props.initialParams.get("trigger_type") || "",
  );
  const [notified, setNotified] = createSignal(() => props.initialParams.get("notified") || "");
  const [since, setSince] = createSignal(() => props.initialParams.get("since") || "");
  const [failedOnly, setFailedOnly] = createSignal(
    () => props.initialParams.get("failed_only") === "true",
  );

  const [runs, setRuns] = createSignal<JobRunItem[]>([]);
  const [hasMore, setHasMore] = createSignal(false);
  const [oldestID, setOldestID] = createSignal(0);
  const [loading, setLoading] = createSignal(true);
  const [loadingMore, setLoadingMore] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("ジョブ実行履歴", "全ジョブの実行結果・通知・所要時間・エラーログ");
  });

  const buildQuery = (beforeID = 0) => {
    const qs = new URLSearchParams();
    qs.set("limit", "50");
    if (jobID()) qs.set("job_id", jobID());
    if (triggerType()) qs.set("trigger_type", triggerType());
    if (notified()) qs.set("notified", notified());
    if (since()) qs.set("since", since());
    if (failedOnly()) qs.set("failed_only", "true");
    if (beforeID > 0) qs.set("before_id", String(beforeID));
    return qs.toString();
  };

  createEffect(
    () => ({
      jobID: jobID(),
      trigger: triggerType(),
      notified: notified(),
      since: since(),
      failed: failedOnly(),
      tick: app.refreshTick(),
    }),
    () => {
      let cancelled = false;
      setLoading(true);
      setError(null);
      apiFetch<JobRunsResponse>(`/api/job-runs?${buildQuery(0)}`)
        .then((res) => {
          if (cancelled) return;
          setRuns(res.runs || []);
          setHasMore(!!res.has_more);
          setOldestID(res.oldest_id || 0);
        })
        .catch((err: unknown) => {
          if (cancelled) return;
          setError(err instanceof Error ? err.message : String(err));
        })
        .finally(() => {
          if (!cancelled) setLoading(false);
        });
      return () => {
        cancelled = true;
      };
    },
  );

  const loadMore = async () => {
    if (loadingMore() || oldestID() <= 0) return;
    setLoadingMore(true);
    try {
      const res = await apiFetch<JobRunsResponse>(`/api/job-runs?${buildQuery(oldestID())}`);
      setRuns((prev) => prev.concat(res.runs || []));
      setHasMore(!!res.has_more);
      setOldestID(res.oldest_id || 0);
    } catch (err) {
      app.toast(err instanceof Error ? err.message : String(err), "danger");
    } finally {
      setLoadingMore(false);
    }
  };

  return (
    <>
      <div class="toolbar">
        <input
          type="text"
          placeholder="job_id で絞り込み"
          value={jobInput()}
          onInput={(e) => setJobInput(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") setJobID(jobInput().trim());
          }}
        />
        <select value={triggerType()} onChange={(e) => setTriggerType(e.currentTarget.value)}>
          <option value="">すべての Trigger</option>
          <option value="schedule">schedule</option>
          <option value="once">once</option>
          <option value="event">event</option>
          <option value="manual">manual</option>
          <option value="next_run">next_run</option>
        </select>
        <select value={notified()} onChange={(e) => setNotified(e.currentTarget.value)}>
          <option value="">通知: すべて</option>
          <option value="true">通知あり</option>
          <option value="false">通知なし</option>
        </select>
        <select value={since()} onChange={(e) => setSince(e.currentTarget.value)}>
          <option value="">全期間</option>
          <option value="6h">直近 6時間</option>
          <option value="24h">直近 24時間</option>
          <option value="7d">直近 7日</option>
        </select>
        <label class="checkbox-pill">
          <input
            type="checkbox"
            checked={failedOnly()}
            onChange={(e) => setFailedOnly(e.currentTarget.checked)}
          />
          失敗のみ
        </label>
        <button
          type="button"
          class="btn btn-primary btn-sm"
          onClick={() => setJobID(jobInput().trim())}
        >
          検索
        </button>
      </div>

      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <div class="card">
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th>ID / 実行日時</th>
                <th>Job ID</th>
                <th>Trigger</th>
                <th>Exit</th>
                <th>通知</th>
                <th>所要時間</th>
                <th>エラー概要</th>
              </tr>
            </thead>
            <tbody>
              <Show
                when={!loading()}
                fallback={
                  <tr>
                    <td colspan={7} class="loading-box">
                      読み込み中…
                    </td>
                  </tr>
                }
              >
                <For
                  each={runs()}
                  fallback={
                    <tr>
                      <td colspan={7} class="empty-box">
                        実行履歴がありません
                      </td>
                    </tr>
                  }
                >
                  {(r) => (
                    <tr
                      class="clickable"
                      onClick={() => navigate(`/jobs/${encodeURIComponent(r.job_id)}`)}
                    >
                      <td class="mono" style={{ "white-space": "nowrap" }}>
                        #{r.id} · {fmtShortTime(r.ran_at)}
                      </td>
                      <td class="mono">
                        <strong>{r.job_id}</strong>
                      </td>
                      <td>
                        <span class="badge">{r.trigger_type}</span>
                      </td>
                      <td>
                        <Show
                          when={r.exit_code === 0}
                          fallback={<span class="badge badge-danger">exit {r.exit_code}</span>}
                        >
                          <span class="badge badge-ok">0</span>
                        </Show>
                      </td>
                      <td>
                        <Show when={r.notified} fallback={<span class="dim">—</span>}>
                          <StatusBadge value={r.priority || "ok"} /> 通知済
                        </Show>
                      </td>
                      <td class="mono">{fmtDuration(r.duration_ms)}</td>
                      <td
                        class={["cell-preview", r.error_summary ? "text-danger" : "dim"]}
                        title={r.error_summary || ""}
                      >
                        {r.error_summary || "—"}
                      </td>
                    </tr>
                  )}
                </For>
              </Show>
            </tbody>
          </table>
        </div>
        <Show when={hasMore()}>
          <div style={{ "margin-top": "12px", "text-align": "center" }}>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              disabled={loadingMore()}
              onClick={loadMore}
            >
              {loadingMore() ? "読み込み中…" : "さらに読み込む"}
            </button>
          </div>
        </Show>
      </div>
    </>
  );
}
