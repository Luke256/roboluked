import { For, Show, createMemo } from "solid-js";
import {
  type CodeLanguage,
  type HighlightToken,
  tokenizeLines,
} from "../lib/highlight.ts";

export function HighlightedTokens(props: { tokens: HighlightToken[] }) {
  return (
    <For each={props.tokens}>
      {(tok) =>
        tok.type === "plain" ? (
          tok.text
        ) : (
          <span class={`tok-${tok.type}`}>{tok.text}</span>
        )
      }
    </For>
  );
}

export function CodeBlock(props: {
  code?: string | null;
  language?: CodeLanguage;
  emptyText?: string;
  tall?: boolean;
  lineNumbers?: boolean;
  style?: Record<string, string>;
}) {
  const lang = () => props.language ?? "text";
  const showLineNumbers = () =>
    props.lineNumbers !== undefined ? props.lineNumbers : lang() !== "text";

  const lines = createMemo(() => {
    const raw = props.code ?? "";
    if (!raw) return [];
    const tokenized = tokenizeLines(raw, lang());
    // Strip a single trailing empty line if the file ends with '\n'
    if (
      tokenized.length > 1 &&
      raw.endsWith("\n") &&
      tokenized[tokenized.length - 1].length === 0
    ) {
      tokenized.pop();
    }
    return tokenized.map((tokens, i) => ({
      lineNo: i + 1,
      tokens,
    }));
  });

  return (
    <Show
      when={lines().length > 0}
      fallback={
        <pre class={["code-block", { tall: props.tall }]} style={props.style}>
          <span class="dim">{props.emptyText ?? "(なし)"}</span>
        </pre>
      }
    >
      <div
        class={[
          "code-viewer",
          { tall: props.tall, "with-ln": showLineNumbers() },
        ]}
        style={props.style}
      >
        <table class="code-table">
          <tbody>
            <For each={lines()}>
              {(line) => (
                <tr>
                  <Show when={showLineNumbers()}>
                    <td class="code-ln">{line.lineNo}</td>
                  </Show>
                  <td class="code-line">
                    <Show when={line.tokens.length > 0} fallback={"\n"}>
                      <HighlightedTokens tokens={line.tokens} />
                    </Show>
                  </td>
                </tr>
              )}
            </For>
          </tbody>
        </table>
      </div>
    </Show>
  );
}
