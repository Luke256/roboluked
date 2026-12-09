import { For, Show, createMemo, createSignal, useContext } from "solid-js";
import type { ApprovalFileDiff } from "../api/types.ts";
import { AppContext } from "../lib/appState.tsx";
import { type DiffRow, computeUnifiedDiff } from "../lib/diff.ts";
import {
  type CodeLanguage,
  type HighlightToken,
  tokenizeLines,
} from "../lib/highlight.ts";
import { HighlightedTokens } from "./CodeBlock.tsx";

function normalizeLang(lang?: string, path?: string): CodeLanguage {
  if (lang === "python" || lang === "json" || lang === "text") return lang;
  if (path?.endsWith(".py")) return "python";
  if (path?.endsWith(".json")) return "json";
  return "text";
}

function DiffRowView(props: {
  row: DiffRow;
  tokens: HighlightToken[];
}) {
  const sign = () =>
    props.row.kind === "add" ? "+" : props.row.kind === "del" ? "-" : " ";

  return (
    <tr class={["diff-row", `diff-row-${props.row.kind}`]}>
      <td class="diff-ln diff-ln-old">{props.row.oldLine ?? ""}</td>
      <td class="diff-ln diff-ln-new">{props.row.newLine ?? ""}</td>
      <td class="diff-sign">{sign()}</td>
      <td class="diff-code">
        <Show when={props.tokens.length > 0} fallback={"\n"}>
          <HighlightedTokens tokens={props.tokens} />
        </Show>
      </td>
    </tr>
  );
}

export function DiffView(props: {
  diff: ApprovalFileDiff;
  defaultFull?: boolean;
}) {
  const app = useContext(AppContext);
  const [showFull, setShowFull] = createSignal(props.defaultFull ?? false);

  const lang = createMemo(() =>
    normalizeLang(props.diff.language, props.diff.path),
  );

  const computed = createMemo(() => {
    const oldText = props.diff.old_text ?? "";
    const newText = props.diff.new_text ?? "";
    const diffRes = computeUnifiedDiff(oldText, newText, 3);
    const oldTokens = tokenizeLines(oldText, lang());
    const newTokens = tokenizeLines(newText, lang());
    return { diffRes, oldTokens, newTokens };
  });

  const tokensForRow = (row: DiffRow): HighlightToken[] => {
    const c = computed();
    if (row.kind === "del") {
      return row.oldLine !== null ? (c.oldTokens[row.oldLine - 1] ?? []) : [];
    }
    return row.newLine !== null ? (c.newTokens[row.newLine - 1] ?? []) : [];
  };

  return (
    <div class="diff-card">
      <div class="diff-header">
        <div class="diff-header-left">
          <span
            class={[
              "badge",
              props.diff.status === "added" ? "badge-ok" : "badge-warn",
            ]}
          >
            {props.diff.status === "added" ? "NEW" : "MODIFIED"}
          </span>
          <span class="mono diff-filename">{props.diff.path}</span>
          <span class="mono diff-stat">
            <Show when={computed().diffRes.additions > 0}>
              <span class="diff-stat-add">+{computed().diffRes.additions}</span>
            </Show>
            <Show when={computed().diffRes.deletions > 0}>
              <span class="diff-stat-del">-{computed().diffRes.deletions}</span>
            </Show>
            <Show when={computed().diffRes.isIdentical}>
              <span class="dim">変更なし</span>
            </Show>
          </span>
          <Show when={props.diff.truncated}>
            <span class="badge badge-warn">truncated</span>
          </Show>
        </div>
        <div class="diff-header-right">
          <Show when={computed().diffRes.hasCollapsedContext}>
            <button
              type="button"
              class="btn btn-ghost btn-sm"
              onClick={() => setShowFull((v) => !v)}
            >
              {showFull() ? "差分のみ" : "全文表示"}
            </button>
          </Show>
          <Show when={props.diff.new_text}>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              onClick={() => void app.copyText(props.diff.new_text || "")}
            >
              Copy
            </button>
          </Show>
        </div>
      </div>

      <Show
        when={!computed().diffRes.isIdentical}
        fallback={
          <div class="diff-empty dim mono">(差分はありません)</div>
        }
      >
        <div class="diff-body">
          <table class="diff-table">
            <tbody>
              <Show
                when={!showFull()}
                fallback={
                  <For each={computed().diffRes.allRows}>
                    {(row) => (
                      <DiffRowView row={row} tokens={tokensForRow(row)} />
                    )}
                  </For>
                }
              >
                <For each={computed().diffRes.hunks}>
                  {(hunk) => (
                    <>
                      <tr class="diff-hunk-row">
                        <td class="diff-ln" colspan={2}>
                          ···
                        </td>
                        <td class="diff-sign" />
                        <td class="diff-hunk-header">{hunk.header}</td>
                      </tr>
                      <For each={hunk.rows}>
                        {(row) => (
                          <DiffRowView row={row} tokens={tokensForRow(row)} />
                        )}
                      </For>
                    </>
                  )}
                </For>
              </Show>
            </tbody>
          </table>
        </div>
      </Show>
    </div>
  );
}

export function DiffFileList(props: { diffs: ApprovalFileDiff[] }) {
  return (
    <div class="diff-list">
      <For each={props.diffs}>{(d) => <DiffView diff={d} />}</For>
    </div>
  );
}
