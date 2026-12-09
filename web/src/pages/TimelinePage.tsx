import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { TimelineMessage } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtTime } from "../lib/format.ts";

interface TimelineResponse {
  messages: TimelineMessage[];
  count: number;
  has_more: boolean;
  oldest_id?: number;
  facets?: {
    sources?: string[];
    channels?: string[];
  };
}

export function TimelinePage(props: { initialParams: URLSearchParams }) {
  const app = useContext(AppContext);

  const [queryInput, setQueryInput] = createSignal(() => props.initialParams.get("q") || "");
  const [query, setQuery] = createSignal(() => props.initialParams.get("q") || "");
  const [source, setSource] = createSignal(() => props.initialParams.get("source") || "");
  const [channel, setChannel] = createSignal(() => props.initialParams.get("channel") || "");
  const [role, setRole] = createSignal(() => props.initialParams.get("role") || "");
  const [since, setSince] = createSignal(() => props.initialParams.get("since") || "");
  const [aroundID, setAroundID] = createSignal(() =>
    Number(props.initialParams.get("around_id") || 0),
  );

  const [sources, setSources] = createSignal<string[]>([]);
  const [channels, setChannels] = createSignal<string[]>([]);
  const [messages, setMessages] = createSignal<TimelineMessage[]>([]);
  const [hasMore, setHasMore] = createSignal(false);
  const [oldestID, setOldestID] = createSignal(0);
  const [loading, setLoading] = createSignal(true);
  const [loadingMore, setLoadingMore] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader("タイムライン", "Discord / traQ / ジョブ通知 / リマインダーの統合ログ");
  });

  const buildQuery = (beforeID = 0) => {
    const qs = new URLSearchParams();
    qs.set("limit", "50");
    if (aroundID() > 0) {
      qs.set("around_id", String(aroundID()));
      if (source()) qs.set("source", source());
      if (channel()) qs.set("channel", channel());
    } else {
      if (query()) qs.set("q", query());
      if (source()) qs.set("source", source());
      if (channel()) qs.set("channel", channel());
      if (role()) qs.set("role", role());
      if (since()) qs.set("since", since());
      if (beforeID > 0) qs.set("before_id", String(beforeID));
    }
    return qs.toString();
  };

  createEffect(
    () => ({
      q: query(),
      source: source(),
      channel: channel(),
      role: role(),
      since: since(),
      around: aroundID(),
      tick: app.refreshTick(),
    }),
    () => {
      let cancelled = false;
      setLoading(true);
      setError(null);
      apiFetch<TimelineResponse>(`/api/timeline?${buildQuery(0)}`)
        .then((res) => {
          if (cancelled) return;
          setMessages(res.messages || []);
          setHasMore(!!res.has_more);
          setOldestID(res.oldest_id || 0);
          if (res.facets) {
            setSources(res.facets.sources || []);
            setChannels(res.facets.channels || []);
          }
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
    if (loadingMore() || oldestID() <= 0 || aroundID() > 0) return;
    setLoadingMore(true);
    try {
      const res = await apiFetch<TimelineResponse>(`/api/timeline?${buildQuery(oldestID())}`);
      setMessages((prev) => prev.concat(res.messages || []));
      setHasMore(!!res.has_more);
      setOldestID(res.oldest_id || 0);
    } catch (err) {
      app.toast(err instanceof Error ? err.message : String(err), "danger");
    } finally {
      setLoadingMore(false);
    }
  };

  const applySearch = () => {
    setAroundID(0);
    setQuery(queryInput().trim());
  };

  return (
    <>
      <div class="toolbar">
        <input
          type="search"
          class="grow"
          placeholder="本文検索 (スペース区切り AND)"
          value={queryInput()}
          onInput={(e) => setQueryInput(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") applySearch();
          }}
        />
        <select
          value={source()}
          onChange={(e) => {
            setAroundID(0);
            setSource(e.currentTarget.value);
          }}
        >
          <option value="">すべての Source</option>
          <For each={sources()}>{(s) => <option value={s}>{s}</option>}</For>
        </select>
        <select
          value={channel()}
          onChange={(e) => {
            setAroundID(0);
            setChannel(e.currentTarget.value);
          }}
        >
          <option value="">すべての Channel</option>
          <For each={channels()}>{(c) => <option value={c}>{c}</option>}</For>
        </select>
        <select
          value={role()}
          onChange={(e) => {
            setAroundID(0);
            setRole(e.currentTarget.value);
          }}
        >
          <option value="">すべての Role</option>
          <option value="user">user</option>
          <option value="assistant">assistant</option>
          <option value="job_notification">job_notification</option>
        </select>
        <select
          value={since()}
          onChange={(e) => {
            setAroundID(0);
            setSince(e.currentTarget.value);
          }}
        >
          <option value="">全期間</option>
          <option value="6h">直近 6時間</option>
          <option value="24h">直近 24時間</option>
          <option value="7d">直近 7日</option>
        </select>
        <button type="button" class="btn btn-primary btn-sm" onClick={applySearch}>
          検索
        </button>
        <Show when={aroundID() > 0}>
          <button type="button" class="btn btn-secondary btn-sm" onClick={() => setAroundID(0)}>
            前後表示を解除
          </button>
        </Show>
      </div>

      <Show when={aroundID() > 0}>
        <div style={{ "margin-bottom": "10px" }}>
          <span class="badge badge-accent badge-wrap">
            メッセージ #{aroundID()} の前後コンテキストを表示中（時系列昇順）
          </span>
        </div>
      </Show>

      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <Show when={!loading()} fallback={<div class="loading-box">読み込み中…</div>}>
        <div class="msg-list">
          <For
            each={messages()}
            fallback={<div class="card empty-box">該当するメッセージがありません</div>}
          >
            {(m) => (
              <div class={["msg-item", `role-${m.role}`, { anchor: aroundID() === m.id }]}>
                <div class="msg-meta">
                  <span class="mono muted">#{m.id}</span>
                  <StatusBadge value={m.role} />
                  <span class="badge">{m.source}</span>
                  <Show when={m.channel}>
                    <span class="badge badge-accent">{m.channel}</span>
                  </Show>
                  <Show when={m.job_id}>
                    <a href={`#/jobs/${encodeURIComponent(m.job_id!)}`} class="badge badge-violet">
                      job:{m.job_id}
                    </a>
                  </Show>
                  <For each={m.trace_ids || []}>
                    {(tid) => (
                      <a href={`#/traces/${tid}`} class="badge badge-ok">
                        ⚡ Trace #{tid} →
                      </a>
                    )}
                  </For>
                  <span class="mono muted" style={{ "margin-left": "auto" }}>
                    {fmtTime(m.created_at)}
                  </span>
                  <button
                    type="button"
                    class="btn btn-ghost btn-sm"
                    onClick={() => setAroundID(m.id)}
                  >
                    前後を見る
                  </button>
                </div>
                <div class="msg-content">{m.content}</div>
              </div>
            )}
          </For>
        </div>

        <Show when={aroundID() === 0 && hasMore()}>
          <div style={{ "margin-top": "14px", "text-align": "center" }}>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              disabled={loadingMore()}
              onClick={loadMore}
            >
              {loadingMore() ? "読み込み中…" : "さらに古いメッセージを読み込む"}
            </button>
          </div>
        </Show>
      </Show>
    </>
  );
}
