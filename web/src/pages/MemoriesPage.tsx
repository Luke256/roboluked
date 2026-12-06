import { For, Show, createEffect, createSignal, onSettled, useContext } from "solid-js";
import { apiFetch } from "../api/client.ts";
import type { MemoryItem, ReminderItem } from "../api/types.ts";
import { StatusBadge } from "../components/Badges.tsx";
import { Modal } from "../components/Modal.tsx";
import { AppContext } from "../lib/appState.tsx";
import { fmtShortTime, fmtTime } from "../lib/format.ts";

export function MemoriesPage(props: { initialParams: URLSearchParams }) {
  const app = useContext(AppContext);
  const [activeTab, setActiveTab] = createSignal<"memories" | "reminders">(() =>
    props.initialParams.get("tab") === "reminders" ? "reminders" : "memories",
  );

  onSettled(() => {
    app.setPageHeader(
      "記憶・リマインダー",
      "長期記憶 (memories) の編集・削除と単発リマインダーの管理",
    );
  });

  return (
    <>
      <div class="tabs">
        <button
          type="button"
          class={["tab", { active: activeTab() === "memories" }]}
          onClick={() => setActiveTab("memories")}
        >
          記憶 (Memories)
        </button>
        <button
          type="button"
          class={["tab", { active: activeTab() === "reminders" }]}
          onClick={() => setActiveTab("reminders")}
        >
          リマインダー (Reminders)
        </button>
      </div>

      <Show when={activeTab() === "memories"} fallback={<RemindersTab />}>
        <MemoriesTab />
      </Show>
    </>
  );
}

function MemoriesTab() {
  const app = useContext(AppContext);
  const [qInput, setQInput] = createSignal("");
  const [q, setQ] = createSignal("");
  const [category, setCategory] = createSignal("");
  const [includeExpired, setIncludeExpired] = createSignal(false);

  const [items, setItems] = createSignal<MemoryItem[]>([]);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  // Create / Edit modal state
  const [addOpen, setAddOpen] = createSignal(false);
  const [newCat, setNewCat] = createSignal("fact");
  const [newContent, setNewContent] = createSignal("");
  const [newExp, setNewExp] = createSignal("");

  const [editing, setEditing] = createSignal<MemoryItem | null>(null);
  const [editContent, setEditContent] = createSignal("");
  const [editExp, setEditExp] = createSignal("");

  createEffect(
    () => ({ q: q(), cat: category(), exp: includeExpired(), tick: app.refreshTick() }),
    ({ q: qVal, cat, exp }) => {
      let cancelled = false;
      setLoading(true);
      setError(null);
      const qs = new URLSearchParams();
      if (cat) qs.set("category", cat);
      if (qVal) qs.set("q", qVal);
      if (exp) qs.set("include_expired", "true");
      apiFetch<{ memories: MemoryItem[] }>(`/api/memories?${qs.toString()}`)
        .then((res) => {
          if (!cancelled) setItems(res.memories || []);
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

  const createMemory = async () => {
    try {
      await apiFetch("/api/memories", {
        method: "POST",
        body: {
          category: newCat(),
          content: newContent(),
          expires_at: newExp().trim(),
        },
      });
      setAddOpen(false);
      setNewContent("");
      setNewExp("");
      app.toast("記憶を追加しました", "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`追加失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    }
  };

  const openEdit = (m: MemoryItem) => {
    setEditing(m);
    setEditContent(m.content);
    setEditExp(m.expires_at ? fmtTime(m.expires_at).slice(0, 16) : "");
  };

  const saveEdit = async () => {
    const target = editing();
    if (!target) return;
    try {
      await apiFetch(`/api/memories/${target.id}`, {
        method: "PUT",
        body: {
          content: editContent(),
          expires_at: editExp().trim(),
        },
      });
      setEditing(null);
      app.toast(`記憶 #${target.id} を更新しました`, "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`更新失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    }
  };

  const removeMemory = async (id: number) => {
    const ok = await app.confirm("記憶の削除", `記憶 #${id} を削除しますか？`, "削除する", true);
    if (!ok) return;
    try {
      await apiFetch(`/api/memories/${id}`, { method: "DELETE" });
      app.toast(`記憶 #${id} を削除しました`, "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`削除失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    }
  };

  return (
    <>
      <div class="toolbar">
        <input
          type="search"
          class="grow"
          placeholder="記憶内容を検索…"
          value={qInput()}
          onInput={(e) => setQInput(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") setQ(qInput().trim());
          }}
        />
        <select value={category()} onChange={(e) => setCategory(e.currentTarget.value)}>
          <option value="">すべてのカテゴリ</option>
          <option value="preference">preference</option>
          <option value="fact">fact</option>
          <option value="job_note">job_note</option>
        </select>
        <label class="checkbox-pill">
          <input
            type="checkbox"
            checked={includeExpired()}
            onChange={(e) => setIncludeExpired(e.currentTarget.checked)}
          />
          期限切れも表示
        </label>
        <button
          type="button"
          class="btn btn-secondary btn-sm"
          onClick={() => setQ(qInput().trim())}
        >
          検索
        </button>
        <button type="button" class="btn btn-primary btn-sm" onClick={() => setAddOpen(true)}>
          ＋ 記憶を追加
        </button>
      </div>

      <Show when={error()}>{(msg) => <div class="error-banner">{msg()}</div>}</Show>

      <div class="card">
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th>ID</th>
                <th>カテゴリ</th>
                <th>内容</th>
                <th>有効期限 / 更新</th>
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
                  each={items()}
                  fallback={
                    <tr>
                      <td colspan={5} class="empty-box">
                        該当する記憶がありません
                      </td>
                    </tr>
                  }
                >
                  {(m) => (
                    <tr>
                      <td class="mono">#{m.id}</td>
                      <td>
                        <span
                          class={[
                            "badge",
                            {
                              "badge-violet": m.category === "preference",
                              "badge-accent": m.category === "fact",
                            },
                          ]}
                        >
                          {m.category}
                        </span>
                        <Show when={m.source_job_id}>
                          <div
                            class="mono dim"
                            style={{ "font-size": "11px", "margin-top": "3px" }}
                          >
                            {m.source_job_id}
                          </div>
                        </Show>
                      </td>
                      <td style={{ "white-space": "pre-wrap", "max-width": "520px" }}>
                        {m.content}
                      </td>
                      <td class="mono" style={{ "font-size": "12px", "white-space": "nowrap" }}>
                        <div>
                          <Show when={m.expires_at} fallback={<span class="dim">無期限</span>}>
                            期限: {fmtShortTime(m.expires_at)}{" "}
                            <Show when={m.expired}>
                              <StatusBadge value="expired" />
                            </Show>
                          </Show>
                        </div>
                        <div class="dim">更新: {fmtShortTime(m.updated_at)}</div>
                      </td>
                      <td>
                        <div class="actions-row">
                          <button
                            type="button"
                            class="btn btn-secondary btn-sm"
                            onClick={() => openEdit(m)}
                          >
                            編集
                          </button>
                          <button
                            type="button"
                            class="btn btn-danger btn-sm"
                            onClick={() => void removeMemory(m.id)}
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

      <Modal
        open={addOpen()}
        title="新しい記憶を追加"
        onClose={() => setAddOpen(false)}
        footer={
          <>
            <button type="button" class="btn btn-secondary" onClick={() => setAddOpen(false)}>
              キャンセル
            </button>
            <button type="button" class="btn btn-primary" onClick={() => void createMemory()}>
              追加する
            </button>
          </>
        }
      >
        <div class="form-group">
          <label>カテゴリ</label>
          <select value={newCat()} onChange={(e) => setNewCat(e.currentTarget.value)}>
            <option value="fact">fact（事実・情報）</option>
            <option value="preference">preference（好み・方針）</option>
            <option value="job_note">job_note（ジョブメモ）</option>
          </select>
        </div>
        <div class="form-group">
          <label>内容</label>
          <textarea
            rows={4}
            placeholder="Bot に覚えておいてほしい内容…"
            value={newContent()}
            onInput={(e) => setNewContent(e.currentTarget.value)}
          />
        </div>
        <div class="form-group">
          <label>有効期限（任意: YYYY-MM-DD HH:MM または空欄で無期限）</label>
          <input
            type="text"
            placeholder="例: 2026-12-31 23:59"
            value={newExp()}
            onInput={(e) => setNewExp(e.currentTarget.value)}
          />
        </div>
      </Modal>

      <Modal
        open={editing() !== null}
        title={editing() ? `記憶 #${editing()!.id} を編集` : ""}
        onClose={() => setEditing(null)}
        footer={
          <>
            <button type="button" class="btn btn-secondary" onClick={() => setEditing(null)}>
              キャンセル
            </button>
            <button type="button" class="btn btn-primary" onClick={() => void saveEdit()}>
              保存
            </button>
          </>
        }
      >
        <div class="form-group">
          <label>内容</label>
          <textarea
            rows={4}
            value={editContent()}
            onInput={(e) => setEditContent(e.currentTarget.value)}
          />
        </div>
        <div class="form-group">
          <label>有効期限（空欄で無期限）</label>
          <input
            type="text"
            placeholder="YYYY-MM-DD HH:MM"
            value={editExp()}
            onInput={(e) => setEditExp(e.currentTarget.value)}
          />
        </div>
      </Modal>
    </>
  );
}

const REMINDER_STATUSES = ["all", "pending", "sent", "cancelled", "expired"] as const;

function RemindersTab() {
  const app = useContext(AppContext);
  const [statusFilter, setStatusFilter] = createSignal<string>("all");
  const [items, setItems] = createSignal<ReminderItem[]>([]);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  const [addOpen, setAddOpen] = createSignal(false);
  const [msg, setMsg] = createSignal("");
  const [at, setAt] = createSignal("");
  const [after, setAfter] = createSignal("");
  const [prio, setPrio] = createSignal("urgent");
  const [ch, setCh] = createSignal("");

  createEffect(
    () => ({ status: statusFilter(), tick: app.refreshTick() }),
    ({ status }) => {
      let cancelled = false;
      setLoading(true);
      setError(null);
      apiFetch<{ reminders: ReminderItem[] }>(
        `/api/reminders?status=${encodeURIComponent(status)}&limit=100`,
      )
        .then((res) => {
          if (!cancelled) setItems(res.reminders || []);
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

  const createReminder = async () => {
    try {
      await apiFetch("/api/reminders", {
        method: "POST",
        body: {
          message: msg(),
          at: at().trim(),
          after: after().trim(),
          priority: prio(),
          channel: ch().trim(),
        },
      });
      setAddOpen(false);
      setMsg("");
      setAt("");
      setAfter("");
      app.toast("リマインダーを予約しました", "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`予約失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    }
  };

  const cancelReminder = async (id: number) => {
    const ok = await app.confirm(
      "リマインダーのキャンセル",
      `リマインダー #${id} をキャンセルしますか？`,
      "キャンセルする",
      true,
    );
    if (!ok) return;
    try {
      await apiFetch(`/api/reminders/${id}/cancel`, { method: "POST" });
      app.toast(`リマインダー #${id} をキャンセルしました`, "ok");
      app.triggerRefresh();
    } catch (err) {
      app.toast(`キャンセル失敗: ${err instanceof Error ? err.message : String(err)}`, "danger");
    }
  };

  return (
    <>
      <div class="toolbar">
        <div class="segmented">
          <For each={REMINDER_STATUSES}>
            {(st) => (
              <button
                type="button"
                class={{ active: statusFilter() === st }}
                onClick={() => setStatusFilter(st)}
              >
                {st === "all" ? "すべて" : st}
              </button>
            )}
          </For>
        </div>
        <button
          type="button"
          class="btn btn-primary btn-sm"
          style={{ "margin-left": "auto" }}
          onClick={() => setAddOpen(true)}
        >
          ＋ リマインダー予約
        </button>
      </div>

      <Show when={error()}>{(m) => <div class="error-banner">{m()}</div>}</Show>

      <div class="card">
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th>ID</th>
                <th>状態</th>
                <th>予定日時</th>
                <th>メッセージ</th>
                <th>優先度 / Ch</th>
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
                  each={items()}
                  fallback={
                    <tr>
                      <td colspan={6} class="empty-box">
                        リマインダーはありません
                      </td>
                    </tr>
                  }
                >
                  {(r) => (
                    <tr>
                      <td class="mono">#{r.id}</td>
                      <td>
                        <StatusBadge value={r.status} />
                      </td>
                      <td class="mono" style={{ "white-space": "nowrap" }}>
                        <div>{fmtTime(r.remind_at)}</div>
                        <Show when={r.fired_at}>
                          <div class="dim" style={{ "font-size": "11px" }}>
                            発火: {fmtShortTime(r.fired_at)}
                          </div>
                        </Show>
                      </td>
                      <td style={{ "white-space": "pre-wrap", "max-width": "420px" }}>
                        {r.message}
                      </td>
                      <td>
                        <StatusBadge value={r.priority} /> <span class="badge">{r.channel}</span>
                      </td>
                      <td>
                        <Show when={r.status === "pending"} fallback={<span class="dim">—</span>}>
                          <button
                            type="button"
                            class="btn btn-danger btn-sm"
                            onClick={() => void cancelReminder(r.id)}
                          >
                            キャンセル
                          </button>
                        </Show>
                      </td>
                    </tr>
                  )}
                </For>
              </Show>
            </tbody>
          </table>
        </div>
      </div>

      <Modal
        open={addOpen()}
        title="新しいリマインダーを予約"
        onClose={() => setAddOpen(false)}
        footer={
          <>
            <button type="button" class="btn btn-secondary" onClick={() => setAddOpen(false)}>
              キャンセル
            </button>
            <button type="button" class="btn btn-primary" onClick={() => void createReminder()}>
              予約する
            </button>
          </>
        }
      >
        <div class="form-group">
          <label>通知メッセージ</label>
          <textarea
            rows={3}
            placeholder="例: ミーティングの時間です"
            value={msg()}
            onInput={(e) => setMsg(e.currentTarget.value)}
          />
        </div>
        <div class="form-group">
          <label>
            絶対時刻 (at: YYYY-MM-DD HH:MM) または 相対時間 (after: 30m, 2h) のどちらか一方
          </label>
          <div class="grid grid-2" style={{ gap: "8px" }}>
            <input
              type="text"
              placeholder="at: 2026-12-06 18:00"
              value={at()}
              onInput={(e) => setAt(e.currentTarget.value)}
            />
            <input
              type="text"
              placeholder="after: 30m"
              value={after()}
              onInput={(e) => setAfter(e.currentTarget.value)}
            />
          </div>
        </div>
        <div class="grid grid-2" style={{ gap: "8px" }}>
          <div class="form-group">
            <label>優先度</label>
            <select value={prio()} onChange={(e) => setPrio(e.currentTarget.value)}>
              <option value="urgent">urgent（即時・おやすみ貫通）</option>
              <option value="casual">casual</option>
            </select>
          </div>
          <div class="form-group">
            <label>論理チャンネル（空欄で既定）</label>
            <input
              type="text"
              placeholder="例: discord_main"
              value={ch()}
              onInput={(e) => setCh(e.currentTarget.value)}
            />
          </div>
        </div>
      </Modal>
    </>
  );
}
