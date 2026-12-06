import { createContext, createSignal } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { OverviewResponse } from "../api/types.ts";
import { fmtUptime } from "./format.ts";

export type ToastKind = "info" | "ok" | "warn" | "danger";

export interface ToastMessage {
  id: number;
  text: string;
  kind: ToastKind;
}

export interface ConfirmState {
  title: string;
  message: string;
  confirmLabel: string;
  danger: boolean;
  resolve: (ok: boolean) => void;
}

export interface SidebarStatus {
  online: boolean;
  label: string;
  meta: string;
  pendingApprovals: number;
  brokenJobs: number;
}

export interface AppCtxValue {
  pageTitle: () => string;
  pageSubtitle: () => string;
  setPageHeader: (title: string, subtitle?: string) => void;
  refreshTick: () => number;
  triggerRefresh: () => void;
  toasts: () => ToastMessage[];
  toast: (text: string, kind?: ToastKind) => void;
  copyText: (text: string) => Promise<void>;
  confirmState: () => ConfirmState | null;
  confirm: (
    title: string,
    message: string,
    confirmLabel?: string,
    danger?: boolean,
  ) => Promise<boolean>;
  closeConfirm: (result: boolean) => void;
  sidebarStatus: () => SidebarStatus;
  applyOverviewIndicators: (ov: OverviewResponse | null) => void;
}

export const AppContext = createContext<AppCtxValue>();

export function createAppState(): AppCtxValue {
  const [pageTitle, setPageTitle] = createSignal("概要");
  const [pageSubtitle, setPageSubtitle] = createSignal("");
  const [refreshTick, setRefreshTick] = createSignal(0);
  const [toasts, setToasts] = createSignal<ToastMessage[]>([]);
  const [confirmState, setConfirmState] = createSignal<ConfirmState | null>(null);
  const [sidebarStatus, setSidebarStatus] = createSignal<SidebarStatus>({
    online: false,
    label: "接続確認中…",
    meta: "—",
    pendingApprovals: 0,
    brokenJobs: 0,
  });

  let nextToastID = 1;

  const setPageHeader = (title: string, subtitle = "") => {
    setPageTitle(title);
    setPageSubtitle(subtitle);
  };

  const triggerRefresh = () => {
    setRefreshTick((n) => n + 1);
  };

  const toast = (text: string, kind: ToastKind = "info") => {
    const id = nextToastID++;
    setToasts((prev) => [...prev, { id, text, kind }]);
    window.setTimeout(() => {
      setToasts((prev) => prev.filter((t) => t.id !== id));
    }, 3600);
  };

  const copyText = async (text: string) => {
    try {
      await navigator.clipboard.writeText(text);
      toast("クリップボードにコピーしました", "ok");
    } catch {
      toast("コピーに失敗しました", "danger");
    }
  };

  const confirm = (
    title: string,
    message: string,
    confirmLabel = "実行する",
    danger = false,
  ): Promise<boolean> => {
    return new Promise((resolve) => {
      setConfirmState({ title, message, confirmLabel, danger, resolve });
    });
  };

  const closeConfirm = (result: boolean) => {
    const cur = confirmState();
    setConfirmState(null);
    cur?.resolve(result);
  };

  const applyOverviewIndicators = (ov: OverviewResponse | null) => {
    if (!ov) {
      setSidebarStatus((prev) => ({ ...prev, online: false, label: "応答なし" }));
      return;
    }
    const sinks = ov.dispatcher?.registered_sinks ?? [];
    setSidebarStatus({
      online: true,
      label: sinks.length > 0 ? `稼働中 (${sinks.join(", ")})` : "稼働中 (管理モード)",
      meta: `稼働 ${fmtUptime(ov.uptime_sec)} · ${ov.timezone || ""}`,
      pendingApprovals: ov.counts?.pending_approvals ?? 0,
      brokenJobs: ov.counts?.jobs?.broken ?? 0,
    });
  };

  return {
    pageTitle,
    pageSubtitle,
    setPageHeader,
    refreshTick,
    triggerRefresh,
    toasts,
    toast,
    copyText,
    confirmState,
    confirm,
    closeConfirm,
    sidebarStatus,
    applyOverviewIndicators,
  };
}

export type Children = JSX.Element;
