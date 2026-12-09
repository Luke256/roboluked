import { For, Match, Show, Switch, createEffect, createSignal, onSettled } from "solid-js";
import { apiFetch } from "./api/client.ts";
import type { OverviewResponse } from "./api/types.ts";
import { ConfirmModalHost } from "./components/Modal.tsx";
import { AppContext, createAppState } from "./lib/appState.tsx";
import { parseHash } from "./lib/router.ts";
import { ApprovalsPage } from "./pages/ApprovalsPage.tsx";
import { JobDetailPage } from "./pages/JobDetailPage.tsx";
import { JobRunsPage } from "./pages/JobRunsPage.tsx";
import { JobsPage } from "./pages/JobsPage.tsx";
import { MemoriesPage } from "./pages/MemoriesPage.tsx";
import { OverviewPage } from "./pages/OverviewPage.tsx";
import { StoreDetailPage } from "./pages/StoreDetailPage.tsx";
import { StoresPage } from "./pages/StoresPage.tsx";
import { SystemPage } from "./pages/SystemPage.tsx";
import { TimelinePage } from "./pages/TimelinePage.tsx";
import { ToolDetailPage } from "./pages/ToolDetailPage.tsx";
import { ToolsPage } from "./pages/ToolsPage.tsx";
import { TraceDetailPage } from "./pages/TraceDetailPage.tsx";
import { TracesPage } from "./pages/TracesPage.tsx";

export default function App() {
  const app = createAppState();
  const [route, setRoute] = createSignal(parseHash(window.location.hash));
  const [sidebarOpen, setSidebarOpen] = createSignal(false);
  const [autoRefreshMs, setAutoRefreshMs] = createSignal(0);
  const [theme, setTheme] = createSignal<"dark" | "light">(
    localStorage.getItem("roboluked_theme") === "light" ? "light" : "dark",
  );

  // Sync theme attribute on <html>
  createEffect(
    () => theme(),
    (t) => {
      if (t === "light") document.documentElement.setAttribute("data-theme", "light");
      else document.documentElement.removeAttribute("data-theme");
      localStorage.setItem("roboluked_theme", t);
    },
  );

  // Hash navigation listener
  onSettled(() => {
    const onHash = () => {
      setRoute(parseHash(window.location.hash));
      setSidebarOpen(false);
    };
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  });

  // Auto-refresh interval
  createEffect(
    () => autoRefreshMs(),
    (ms) => {
      if (ms <= 0) return;
      const timer = window.setInterval(() => {
        if (!document.hidden && app.confirmState() === null) {
          app.triggerRefresh();
        }
      }, ms);
      return () => window.clearInterval(timer);
    },
  );

  // Keep sidebar live indicators fresh on non-overview routes
  createEffect(
    () => ({ section: route().section, tick: app.refreshTick() }),
    ({ section }) => {
      if (section === "overview") return;
      let cancelled = false;
      apiFetch<OverviewResponse>("/api/overview?window=24h")
        .then((ov) => {
          if (!cancelled) app.applyOverviewIndicators(ov);
        })
        .catch(() => {
          if (!cancelled) app.applyOverviewIndicators(null);
        });
      return () => {
        cancelled = true;
      };
    },
  );

  const toggleTheme = () => setTheme((t) => (t === "light" ? "dark" : "light"));

  return (
    <AppContext value={app}>
      <div class="app-shell">
        <aside class={["sidebar", { open: sidebarOpen() }]}>
          <div class="brand">
            <div class="brand-mark">R</div>
            <div>
              <div class="brand-title">roboluked</div>
              <div class="brand-sub">Admin &amp; Trace Console</div>
            </div>
            <button
              type="button"
              class="icon-btn mobile-only"
              aria-label="閉じる"
              onClick={() => setSidebarOpen(false)}
            >
              ✕
            </button>
          </div>

          <nav class="nav">
            <div class="nav-section">観測・調査</div>
            <a href="#/overview" class={["nav-item", { active: route().section === "overview" }]}>
              <span class="nav-icon">◈</span>
              <span>概要</span>
            </a>
            <a href="#/traces" class={["nav-item", { active: route().section === "traces" }]}>
              <span class="nav-icon">⚡</span>
              <span>Agent トレース</span>
            </a>
            <a href="#/timeline" class={["nav-item", { active: route().section === "timeline" }]}>
              <span class="nav-icon">≡</span>
              <span>タイムライン</span>
            </a>
            <a href="#/job-runs" class={["nav-item", { active: route().section === "job-runs" }]}>
              <span class="nav-icon">⏱</span>
              <span>ジョブ実行履歴</span>
            </a>

            <div class="nav-section">管理・操作</div>
            <a href="#/jobs" class={["nav-item", { active: route().section === "jobs" }]}>
              <span class="nav-icon">⚙</span>
              <span>ジョブ</span>
              <Show when={app.sidebarStatus().brokenJobs > 0}>
                <span class="nav-badge badge-danger">{app.sidebarStatus().brokenJobs}</span>
              </Show>
            </a>
            <a href="#/approvals" class={["nav-item", { active: route().section === "approvals" }]}>
              <span class="nav-icon">✓</span>
              <span>承認リクエスト</span>
              <Show when={app.sidebarStatus().pendingApprovals > 0}>
                <span class="nav-badge badge-warn">{app.sidebarStatus().pendingApprovals}</span>
              </Show>
            </a>
            <a href="#/tools" class={["nav-item", { active: route().section === "tools" }]}>
              <span class="nav-icon">⚒</span>
              <span>カスタムツール</span>
            </a>
            <a href="#/stores" class={["nav-item", { active: route().section === "stores" }]}>
              <span class="nav-icon">⛁</span>
              <span>データストア</span>
            </a>
            <a href="#/memories" class={["nav-item", { active: route().section === "memories" }]}>
              <span class="nav-icon">◎</span>
              <span>記憶・リマインダー</span>
            </a>

            <div class="nav-section">システム</div>
            <a href="#/system" class={["nav-item", { active: route().section === "system" }]}>
              <span class="nav-icon">⊞</span>
              <span>設定・状態</span>
            </a>
          </nav>

          <div class="sidebar-footer">
            <div class="status-line">
              <span class={["status-dot", app.sidebarStatus().online ? "online" : "offline"]} />
              <span>{app.sidebarStatus().label}</span>
            </div>
            <div class="status-meta">{app.sidebarStatus().meta}</div>
          </div>
        </aside>

        <Show when={sidebarOpen()}>
          <div class="sidebar-backdrop" onClick={() => setSidebarOpen(false)} />
        </Show>

        <div class="main-wrap">
          <header class="topbar">
            <div class="topbar-left">
              <button
                type="button"
                class="icon-btn mobile-only"
                aria-label="メニュー"
                onClick={() => setSidebarOpen(true)}
              >
                ☰
              </button>
              <h1 class="page-title">{app.pageTitle()}</h1>
              <span class="page-subtitle">{app.pageSubtitle()}</span>
            </div>
            <div class="topbar-right">
              <label class="refresh-select" title="自動更新間隔">
                <span class="muted refresh-label">自動更新</span>
                <select
                  aria-label="自動更新間隔"
                  value={String(autoRefreshMs())}
                  onChange={(e) => setAutoRefreshMs(Number(e.currentTarget.value))}
                >
                  <option value="0">OFF</option>
                  <option value="10000">10秒</option>
                  <option value="30000">30秒</option>
                </select>
              </label>
              <button
                type="button"
                class="btn btn-secondary btn-sm refresh-btn"
                title="再読み込み"
                aria-label="再読み込み"
                onClick={() => app.triggerRefresh()}
              >
                <span aria-hidden="true">↻</span>
                <span class="refresh-btn-text">更新</span>
              </button>
              <button
                type="button"
                class="icon-btn"
                title="テーマ切替"
                aria-label="テーマ切替"
                onClick={toggleTheme}
              >
                ◐
              </button>
            </div>
          </header>

          <main class="content">
            <Switch fallback={<OverviewPage />}>
              <Match when={route().section === "overview"}>
                <OverviewPage />
              </Match>
              <Match when={route().section === "traces" && route().id !== ""}>
                <TraceDetailPage traceID={route().id} />
              </Match>
              <Match when={route().section === "traces"}>
                <TracesPage initialParams={route().params} />
              </Match>
              <Match when={route().section === "timeline"}>
                <TimelinePage initialParams={route().params} />
              </Match>
              <Match when={route().section === "job-runs"}>
                <JobRunsPage initialParams={route().params} />
              </Match>
              <Match when={route().section === "jobs" && route().id !== ""}>
                <JobDetailPage jobID={route().id} />
              </Match>
              <Match when={route().section === "jobs"}>
                <JobsPage />
              </Match>
              <Match when={route().section === "tools" && route().id !== ""}>
                <ToolDetailPage toolID={route().id} />
              </Match>
              <Match when={route().section === "tools"}>
                <ToolsPage />
              </Match>
              <Match when={route().section === "stores" && route().id !== ""}>
                <StoreDetailPage storeName={route().id} />
              </Match>
              <Match when={route().section === "stores"}>
                <StoresPage />
              </Match>
              <Match when={route().section === "approvals"}>
                <ApprovalsPage />
              </Match>
              <Match when={route().section === "memories"}>
                <MemoriesPage initialParams={route().params} />
              </Match>
              <Match when={route().section === "system"}>
                <SystemPage />
              </Match>
            </Switch>
          </main>
        </div>
      </div>

      <ConfirmModalHost />

      <div class="toast-stack">
        <For each={app.toasts()}>{(t) => <div class={["toast", t.kind]}>{t.text}</div>}</For>
      </div>
    </AppContext>
  );
}
