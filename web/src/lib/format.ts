export function fmtNum(n: number | null | undefined): string {
  if (n === null || n === undefined || Number.isNaN(Number(n))) return "0";
  return Number(n).toLocaleString("ja-JP");
}

export function fmtDuration(ms: number | null | undefined): string {
  if (ms === null || ms === undefined) return "—";
  const v = Number(ms);
  if (v < 1000) return `${v}ms`;
  if (v < 60000) return `${(v / 1000).toFixed(2)}s`;
  const min = Math.floor(v / 60000);
  const sec = ((v % 60000) / 1000).toFixed(1);
  return `${min}m ${sec}s`;
}

export function fmtUptime(sec: number | null | undefined): string {
  if (!sec || sec < 0) return "0s";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d}d ${h}h ${m}m`;
  if (h > 0) return `${h}h ${m}m`;
  return `${m}m ${sec % 60}s`;
}

export function fmtBytes(bytes: number | null | undefined): string {
  if (!bytes) return "0 B";
  const units = ["B", "KB", "MB", "GB"];
  let idx = 0;
  let v = Number(bytes);
  while (v >= 1024 && idx < units.length - 1) {
    v /= 1024;
    idx++;
  }
  return `${idx === 0 ? v : v.toFixed(1)} ${units[idx]}`;
}

export function fmtTime(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (x: number) => String(x).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function fmtShortTime(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (x: number) => String(x).padStart(2, "0");
  return `${pad(d.getMonth() + 1)}/${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function fmtJSON(v: unknown): string {
  if (v === null || v === undefined) return "";
  if (typeof v === "string") return v;
  try {
    return JSON.stringify(v, null, 2);
  } catch {
    return "[unserializable]";
  }
}

export function statusTone(status: string | null | undefined): string {
  const s = String(status || "").toLowerCase();
  if (["active", "ok", "reply", "approved", "sent", "assistant"].includes(s)) return "badge-ok";
  if (["paused", "pending", "draft", "casual", "revised", "warn", "job_notification"].includes(s))
    return "badge-warn";
  if (["broken", "error", "rejected", "expired", "failed", "urgent"].includes(s))
    return "badge-danger";
  if (["chat", "auto_job", "ambient_chat", "llm_wrap", "running", "user"].includes(s))
    return "badge-accent";
  if (["react"].includes(s)) return "badge-violet";
  return "";
}
