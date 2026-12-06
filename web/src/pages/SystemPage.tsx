import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { AttachmentItem, ConfigResponse } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtBytes, fmtNum, fmtShortTime } from "../lib/format.ts";

export function SystemPage() {
  const app = useContext(AppContext);
  const [cfg, setCfg] = createSignal<ConfigResponse | null>(null);
  const [attachments, setAttachments] = createSignal<AttachmentItem[]>([]);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  onSettled(() => {
    app.setPageHeader(
      "設定・状態",
      "読み込み済み config.yaml（シークレット非表示）と添付キャッシュ",
    );
  });

  createEffect(
    () => app.refreshTick(),
    () => {
      let cancelled = false;
      setLoading((prev) => (cfg() === null ? true : prev));
      setError(null);
      Promise.all([
        apiFetch<ConfigResponse>("/api/config"),
        apiFetch<{ attachments: AttachmentItem[] }>("/api/attachments?limit=50"),
      ])
        .then(([c, a]) => {
          if (cancelled) return;
          setCfg(c);
          setAttachments(a.attachments || []);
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

  return (
    <>
      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <Show
        when={!loading() || cfg() !== null}
        fallback={<div class="loading-box">読み込み中…</div>}
      >
        <Show when={cfg()}>
          {(c) => (
            <>
              <div class="grid grid-2" style={{ "margin-bottom": "16px" }}>
                <div class="card">
                  <div class="card-header">
                    <h2 class="card-title">LLM モデル &amp; ルーティング</h2>
                  </div>
                  <div class="kv-grid" style={{ "margin-bottom": "12px" }}>
                    <div>
                      <div class="kv-label">日次コール上限</div>
                      <div class="kv-val mono">{fmtNum(c().llm.daily_call_limit)}</div>
                    </div>
                    <div>
                      <div class="kv-label">最大ステップ (Chat / Auto)</div>
                      <div class="kv-val mono">
                        {c().llm.agent_max_steps_chat} / {c().llm.agent_max_steps_auto}
                      </div>
                    </div>
                  </div>
                  <div class="table-wrap" style={{ "margin-bottom": "12px" }}>
                    <table>
                      <thead>
                        <tr>
                          <th>Profile</th>
                          <th>Provider</th>
                          <th>Model</th>
                        </tr>
                      </thead>
                      <tbody>
                        <For each={c().llm.models}>
                          {(m) => (
                            <tr>
                              <td class="mono">{m.profile}</td>
                              <td>{m.provider}</td>
                              <td class="mono">{m.model}</td>
                            </tr>
                          )}
                        </For>
                      </tbody>
                    </table>
                  </div>
                  <div class="kv-grid">
                    <For each={Object.entries(c().llm.routes)}>
                      {([k, v]) => (
                        <div>
                          <div class="kv-label">{k}</div>
                          <div class="kv-val mono">{v || "(disabled)"}</div>
                        </div>
                      )}
                    </For>
                  </div>
                </div>

                <div class="card">
                  <div class="card-header">
                    <h2 class="card-title">フロントエンド・ランタイム設定</h2>
                  </div>
                  <div class="kv-grid">
                    <div>
                      <div class="kv-label">Timezone</div>
                      <div class="kv-val mono">{c().timezone}</div>
                    </div>
                    <div>
                      <div class="kv-label">Discord</div>
                      <div class="kv-val">
                        <StatusBadge
                          value={c().frontends.discord.enabled ? "active" : "disabled"}
                        />{" "}
                        <span class="muted">
                          ({c().frontends.discord.allowed_user_count} users)
                        </span>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">traQ</div>
                      <div class="kv-val">
                        <StatusBadge value={c().frontends.traq.enabled ? "active" : "disabled"} />{" "}
                        <Show when={c().frontends.traq.markov_enabled}>
                          <span class="badge badge-violet">Markov</span>
                        </Show>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">Webhook</div>
                      <div class="kv-val">
                        <StatusBadge
                          value={c().frontends.webhook.enabled ? "active" : "disabled"}
                        />{" "}
                        <Show when={c().frontends.webhook.enabled}>
                          <span class="mono">{c().frontends.webhook.listen_addr}</span>
                        </Show>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">Dashboard</div>
                      <div class="kv-val">
                        <StatusBadge
                          value={c().frontends.dashboard.enabled ? "active" : "disabled"}
                        />{" "}
                        <span class="mono">{c().frontends.dashboard.listen_addr}</span>
                        <div class="dim mono" style={{ "font-size": "11px" }}>
                          static: {c().frontends.dashboard.static_dir}
                        </div>
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">Agent Trace 保持</div>
                      <div class="kv-val mono">
                        {c().agent_trace.enabled
                          ? `max=${c().agent_trace.max_records} / ${c().agent_trace.retention_days}日`
                          : "無効"}
                      </div>
                    </div>
                    <div>
                      <div class="kv-label">呼び名 (bot.names)</div>
                      <div class="kv-val">{(c().bot.names || []).join(", ")}</div>
                    </div>
                    <div>
                      <div class="kv-label">履歴設定</div>
                      <div class="kv-val mono">
                        limit={c().bot.history_limit} / cross=
                        {c().bot.cross_frontend_history_limit} / {c().bot.history_max_age_hours}h
                      </div>
                    </div>
                  </div>
                  <div style={{ "margin-top": "14px" }}>
                    <div class="kv-label">job_secrets.env に定義済みのキー名（値は非表示）</div>
                    <div
                      style={{
                        "margin-top": "6px",
                        display: "flex",
                        "flex-wrap": "wrap",
                        gap: "6px",
                      }}
                    >
                      <For
                        each={c().job_secret_keys || []}
                        fallback={<span class="muted">なし</span>}
                      >
                        {(k) => <span class="badge">{k}</span>}
                      </For>
                    </div>
                  </div>
                </div>
              </div>

              <div class="card" style={{ "margin-bottom": "16px" }}>
                <div class="card-header">
                  <h2 class="card-title">論理チャンネル定義 (channels)</h2>
                </div>
                <div class="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>論理名</th>
                        <th>説明</th>
                        <th>ターゲット</th>
                        <th>Listen</th>
                        <th>AlwaysRespond</th>
                      </tr>
                    </thead>
                    <tbody>
                      <For
                        each={c().channels || []}
                        fallback={
                          <tr>
                            <td colspan={5} class="muted">
                              channels 未設定
                            </td>
                          </tr>
                        }
                      >
                        {(ch) => (
                          <tr>
                            <td class="mono">{ch.name}</td>
                            <td>{ch.description || "—"}</td>
                            <td class="mono" style={{ "font-size": "12px" }}>
                              <For each={ch.targets || []}>
                                {(t) => (
                                  <div>
                                    {t.frontend}:{t.channel_id}
                                  </div>
                                )}
                              </For>
                            </td>
                            <td>
                              <Show when={ch.listen} fallback={<span class="dim">false</span>}>
                                <StatusBadge value="active" />
                              </Show>
                            </td>
                            <td>
                              <Show
                                when={ch.always_respond}
                                fallback={<span class="dim">false</span>}
                              >
                                <StatusBadge value="warn" label="true" />
                              </Show>
                            </td>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  </table>
                </div>
              </div>

              <div class="card">
                <div class="card-header">
                  <h2 class="card-title">添付ファイルキャッシュ (attachments)</h2>
                  <span class="badge">{attachments().length} 件</span>
                </div>
                <div class="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>ID</th>
                        <th>ファイル名</th>
                        <th>Source</th>
                        <th>Content-Type</th>
                        <th>サイズ</th>
                        <th>有効期限</th>
                      </tr>
                    </thead>
                    <tbody>
                      <For
                        each={attachments()}
                        fallback={
                          <tr>
                            <td colspan={6} class="muted">
                              キャッシュされている添付ファイルはありません
                            </td>
                          </tr>
                        }
                      >
                        {(a) => (
                          <tr>
                            <td class="mono" style={{ "font-size": "12px" }}>
                              {a.id}
                            </td>
                            <td>{a.filename}</td>
                            <td>
                              <StatusBadge value={a.source} />
                            </td>
                            <td class="mono" style={{ "font-size": "12px" }}>
                              {a.content_type}
                            </td>
                            <td class="mono">{fmtBytes(a.size_bytes)}</td>
                            <td class="mono">
                              {fmtShortTime(a.expires_at)}{" "}
                              <Show when={a.expired}>
                                <StatusBadge value="expired" />
                              </Show>
                            </td>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  </table>
                </div>
              </div>
            </>
          )}
        </Show>
      </Show>
    </>
  );
}
