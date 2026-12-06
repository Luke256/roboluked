import { statusTone } from "../lib/format.ts";

export function StatusBadge(props: { value?: string | null; label?: string }) {
  return (
    <span class={["badge", statusTone(props.value)]}>{props.label ?? props.value ?? "—"}</span>
  );
}
