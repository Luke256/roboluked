export interface ParsedRoute {
  section: string;
  id: string;
  params: URLSearchParams;
  raw: string;
}

export function parseHash(hash: string): ParsedRoute {
  const raw = (hash || "#/overview").replace(/^#\/?/, "");
  const [pathPart, queryPart] = raw.split("?");
  const segments = (pathPart || "overview").split("/").filter(Boolean);
  return {
    section: segments[0] || "overview",
    id: segments[1] ? decodeURIComponent(segments[1]) : "",
    params: new URLSearchParams(queryPart || ""),
    raw,
  };
}

export function navigate(target: string): void {
  const normalized = target.startsWith("#")
    ? target
    : `#${target.startsWith("/") ? target : "/" + target}`;
  if (window.location.hash === normalized) {
    window.dispatchEvent(new HashChangeEvent("hashchange"));
  } else {
    window.location.hash = normalized;
  }
}
