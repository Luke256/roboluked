export type CodeLanguage = "python" | "json" | "text";

export type TokenType =
  | "plain"
  | "comment"
  | "string"
  | "number"
  | "keyword"
  | "builtin"
  | "constant"
  | "function"
  | "decorator"
  | "property"
  | "operator"
  | "punctuation";

export interface HighlightToken {
  type: TokenType;
  text: string;
}

const PY_KEYWORDS = new Set([
  "and",
  "as",
  "assert",
  "async",
  "await",
  "break",
  "class",
  "continue",
  "def",
  "del",
  "elif",
  "else",
  "except",
  "finally",
  "for",
  "from",
  "global",
  "if",
  "import",
  "in",
  "is",
  "lambda",
  "match",
  "case",
  "nonlocal",
  "not",
  "or",
  "pass",
  "raise",
  "return",
  "try",
  "while",
  "with",
  "yield",
]);

const PY_CONSTANTS = new Set(["True", "False", "None", "Ellipsis", "NotImplemented"]);

const PY_BUILTINS = new Set([
  "abs",
  "all",
  "any",
  "ascii",
  "bin",
  "bool",
  "breakpoint",
  "bytearray",
  "bytes",
  "callable",
  "chr",
  "classmethod",
  "cls",
  "compile",
  "complex",
  "delattr",
  "dict",
  "dir",
  "divmod",
  "enumerate",
  "eval",
  "exec",
  "filter",
  "float",
  "format",
  "frozenset",
  "getattr",
  "globals",
  "hasattr",
  "hash",
  "help",
  "hex",
  "id",
  "input",
  "int",
  "isinstance",
  "issubclass",
  "iter",
  "len",
  "list",
  "locals",
  "map",
  "max",
  "memoryview",
  "min",
  "next",
  "object",
  "oct",
  "open",
  "ord",
  "pow",
  "print",
  "property",
  "range",
  "repr",
  "reversed",
  "round",
  "self",
  "set",
  "setattr",
  "slice",
  "sorted",
  "staticmethod",
  "str",
  "sum",
  "super",
  "tuple",
  "type",
  "vars",
  "zip",
  "BaseException",
  "Exception",
  "ValueError",
  "TypeError",
  "KeyError",
  "IndexError",
  "RuntimeError",
  "OSError",
  "FileNotFoundError",
  "TimeoutError",
  "AssertionError",
  "AttributeError",
  "ImportError",
  "StopIteration",
]);

const PY_STRING_PREFIXES = new Set([
  "r",
  "u",
  "b",
  "f",
  "rb",
  "br",
  "rf",
  "fr",
  "R",
  "U",
  "B",
  "F",
  "RB",
  "BR",
  "RF",
  "FR",
  "rB",
  "Rb",
  "bR",
  "Br",
  "rF",
  "Rf",
  "fR",
  "Fr",
]);

function pushToken(tokens: HighlightToken[], type: TokenType, text: string) {
  if (!text) return;
  const last = tokens[tokens.length - 1];
  if (last && last.type === type) {
    last.text += text;
  } else {
    tokens.push({ type, text });
  }
}

function isIdentStart(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return (c >= 65 && c <= 90) || (c >= 97 && c <= 122) || c === 95;
}

function isIdentPart(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return (c >= 65 && c <= 90) || (c >= 97 && c <= 122) || (c >= 48 && c <= 57) || c === 95;
}

function isDigit(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return c >= 48 && c <= 57;
}

function tokenizeJSONLine(line: string): HighlightToken[] {
  const tokens: HighlightToken[] = [];
  const len = line.length;
  let i = 0;

  while (i < len) {
    const ch = line[i];

    // Whitespace
    if (ch === " " || ch === "\t") {
      const start = i;
      while (i < len && (line[i] === " " || line[i] === "\t")) i++;
      pushToken(tokens, "plain", line.slice(start, i));
      continue;
    }

    // String (or property key if followed by ':')
    if (ch === '"') {
      const start = i;
      i++;
      while (i < len) {
        if (line[i] === "\\") {
          i += 2;
          continue;
        }
        if (line[i] === '"') {
          i++;
          break;
        }
        i++;
      }
      let look = i;
      while (look < len && (line[look] === " " || line[look] === "\t")) look++;
      const isKey = look < len && line[look] === ":";
      pushToken(tokens, isKey ? "property" : "string", line.slice(start, i));
      continue;
    }

    // Number
    if (ch === "-" || isDigit(ch)) {
      const rest = line.slice(i);
      const m = /^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/.exec(rest);
      if (m) {
        pushToken(tokens, "number", m[0]);
        i += m[0].length;
        continue;
      }
    }

    // Booleans / null
    if (line.startsWith("true", i) && (i + 4 >= len || !isIdentPart(line[i + 4]))) {
      pushToken(tokens, "constant", "true");
      i += 4;
      continue;
    }
    if (line.startsWith("false", i) && (i + 5 >= len || !isIdentPart(line[i + 5]))) {
      pushToken(tokens, "constant", "false");
      i += 5;
      continue;
    }
    if (line.startsWith("null", i) && (i + 4 >= len || !isIdentPart(line[i + 4]))) {
      pushToken(tokens, "constant", "null");
      i += 4;
      continue;
    }

    // Punctuation
    if ("{}[]:,".includes(ch)) {
      pushToken(tokens, "punctuation", ch);
      i++;
      continue;
    }

    pushToken(tokens, "plain", ch);
    i++;
  }

  return tokens;
}

function tokenizePythonLines(lines: string[]): HighlightToken[][] {
  let multilineQuote: '"""' | "'''" | null = null;
  const result: HighlightToken[][] = [];

  for (const line of lines) {
    const tokens: HighlightToken[] = [];
    const len = line.length;
    let i = 0;
    let prevSigWord = "";

    // Continue an open triple-quoted string from a previous line.
    if (multilineQuote !== null) {
      const start = 0;
      let closed = false;
      while (i < len) {
        if (line[i] === "\\") {
          i += 2;
          continue;
        }
        if (line.startsWith(multilineQuote, i)) {
          i += 3;
          multilineQuote = null;
          closed = true;
          break;
        }
        i++;
      }
      pushToken(tokens, "string", line.slice(start, closed ? i : len));
      if (!closed) {
        result.push(tokens);
        continue;
      }
    }

    while (i < len) {
      const ch = line[i];

      // Whitespace
      if (ch === " " || ch === "\t") {
        const start = i;
        while (i < len && (line[i] === " " || line[i] === "\t")) i++;
        pushToken(tokens, "plain", line.slice(start, i));
        continue;
      }

      // Comment
      if (ch === "#") {
        pushToken(tokens, "comment", line.slice(i));
        break;
      }

      // Decorator (when at start of statement / only whitespace before '@')
      if (ch === "@" && tokens.every((t) => t.type === "plain" && t.text.trim() === "")) {
        const m = /^@[A-Za-z_][A-Za-z0-9_.]*/.exec(line.slice(i));
        if (m) {
          pushToken(tokens, "decorator", m[0]);
          i += m[0].length;
          prevSigWord = "";
          continue;
        }
      }

      // Prefixed or plain string literal
      let strPrefixLen = 0;
      if (
        i + 2 < len &&
        PY_STRING_PREFIXES.has(line.slice(i, i + 2)) &&
        (line[i + 2] === '"' || line[i + 2] === "'")
      ) {
        strPrefixLen = 2;
      } else if (
        i + 1 < len &&
        PY_STRING_PREFIXES.has(ch) &&
        (line[i + 1] === '"' || line[i + 1] === "'")
      ) {
        strPrefixLen = 1;
      }

      if (strPrefixLen > 0 || ch === '"' || ch === "'") {
        const start = i;
        i += strPrefixLen;
        const quoteChar = line[i];
        const triple = quoteChar === '"' ? '"""' : "'''";
        if (line.startsWith(triple, i)) {
          i += 3;
          let closed = false;
          while (i < len) {
            if (line[i] === "\\") {
              i += 2;
              continue;
            }
            if (line.startsWith(triple, i)) {
              i += 3;
              closed = true;
              break;
            }
            i++;
          }
          if (!closed) {
            multilineQuote = triple;
          }
          pushToken(tokens, "string", line.slice(start, closed ? i : len));
          prevSigWord = "";
          continue;
        } else {
          i++;
          while (i < len) {
            if (line[i] === "\\") {
              i += 2;
              continue;
            }
            if (line[i] === quoteChar) {
              i++;
              break;
            }
            i++;
          }
          pushToken(tokens, "string", line.slice(start, i));
          prevSigWord = "";
          continue;
        }
      }

      // Number
      if (isDigit(ch) || (ch === "." && i + 1 < len && isDigit(line[i + 1]))) {
        const rest = line.slice(i);
        const m =
          /^(?:0[xX][0-9a-fA-F_]+|0[bB][01_]+|0[oO][0-7_]+|(?:\d[\d_]*\.(?:\d[\d_]*)?|\.\d[\d_]*)(?:[eE][+-]?\d[\d_]*)?[jJ]?|\d[\d_]*(?:[eE][+-]?\d[\d_]*)?[jJ]?)/.exec(
            rest,
          );
        if (m) {
          pushToken(tokens, "number", m[0]);
          i += m[0].length;
          prevSigWord = "";
          continue;
        }
      }

      // Identifier / keyword / builtin / function
      if (isIdentStart(ch)) {
        const start = i;
        i++;
        while (i < len && isIdentPart(line[i])) i++;
        const word = line.slice(start, i);
        if (prevSigWord === "def" || prevSigWord === "class") {
          pushToken(tokens, "function", word);
        } else if (PY_KEYWORDS.has(word)) {
          pushToken(tokens, "keyword", word);
        } else if (PY_CONSTANTS.has(word)) {
          pushToken(tokens, "constant", word);
        } else if (PY_BUILTINS.has(word)) {
          pushToken(tokens, "builtin", word);
        } else if (i < len && line[i] === "(") {
          pushToken(tokens, "function", word);
        } else {
          pushToken(tokens, "plain", word);
        }
        prevSigWord = word;
        continue;
      }

      // Multi-char operators
      const two = line.slice(i, i + 2);
      if (
        two === "==" ||
        two === "!=" ||
        two === "<=" ||
        two === ">=" ||
        two === "//" ||
        two === "**" ||
        two === "->" ||
        two === ":=" ||
        two === "<<" ||
        two === ">>" ||
        two === "+=" ||
        two === "-=" ||
        two === "*=" ||
        two === "/=" ||
        two === "%=" ||
        two === "&=" ||
        two === "|=" ||
        two === "^="
      ) {
        pushToken(tokens, "operator", two);
        i += 2;
        prevSigWord = "";
        continue;
      }

      // Single-char operators
      if ("+-*/%=<>&|^~!@".includes(ch)) {
        pushToken(tokens, "operator", ch);
        i++;
        prevSigWord = "";
        continue;
      }

      // Punctuation
      if ("()[]{},:;.".includes(ch)) {
        pushToken(tokens, "punctuation", ch);
        i++;
        prevSigWord = "";
        continue;
      }

      pushToken(tokens, "plain", ch);
      i++;
      prevSigWord = "";
    }

    result.push(tokens);
  }

  return result;
}

export function splitNormalizedLines(text: string): string[] {
  if (!text) return [];
  const normalized = text.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  return normalized.split("\n");
}

export function tokenizeLines(code: string, language: CodeLanguage): HighlightToken[][] {
  if (!code) return [];
  const lines = splitNormalizedLines(code);
  if (language === "python") {
    return tokenizePythonLines(lines);
  }
  if (language === "json") {
    return lines.map(tokenizeJSONLine);
  }
  return lines.map((line) => (line ? [{ type: "plain", text: line }] : []));
}
