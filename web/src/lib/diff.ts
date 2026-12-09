export type DiffRowKind = "context" | "add" | "del";

export interface DiffRow {
  kind: DiffRowKind;
  oldLine: number | null;
  newLine: number | null;
  text: string;
}

export interface DiffHunk {
  oldStart: number;
  oldCount: number;
  newStart: number;
  newCount: number;
  header: string;
  rows: DiffRow[];
}

export interface UnifiedDiffResult {
  hunks: DiffHunk[];
  allRows: DiffRow[];
  additions: number;
  deletions: number;
  isIdentical: boolean;
  hasCollapsedContext: boolean;
}

export function splitDiffLines(text: string): string[] {
  if (!text) return [];
  const normalized = text.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const trimmed = normalized.endsWith("\n") ? normalized.slice(0, -1) : normalized;
  if (trimmed === "" && normalized === "\n") return [""];
  return trimmed.split("\n");
}

/**
 * Myers O(ND) line-based shortest edit script.
 * Falls back cleanly to delete-all + add-all if the edit distance exceeds maxD
 * so huge completely-rewritten files never stall the browser.
 */
function myersDiffRows(a: string[], b: string[], maxD = 1500): DiffRow[] {
  const n = a.length;
  const m = b.length;

  if (n === 0 && m === 0) return [];
  if (n === 0) {
    return b.map((text, idx) => ({
      kind: "add",
      oldLine: null,
      newLine: idx + 1,
      text,
    }));
  }
  if (m === 0) {
    return a.map((text, idx) => ({
      kind: "del",
      oldLine: idx + 1,
      newLine: null,
      text,
    }));
  }

  // Strip common prefix and suffix to dramatically reduce work for typical edits.
  let prefix = 0;
  while (prefix < n && prefix < m && a[prefix] === b[prefix]) {
    prefix++;
  }
  let suffix = 0;
  while (suffix < n - prefix && suffix < m - prefix && a[n - 1 - suffix] === b[m - 1 - suffix]) {
    suffix++;
  }

  const midA = a.slice(prefix, n - suffix);
  const midB = b.slice(prefix, m - suffix);
  const midN = midA.length;
  const midM = midB.length;

  const prefixRows: DiffRow[] = [];
  for (let i = 0; i < prefix; i++) {
    prefixRows.push({
      kind: "context",
      oldLine: i + 1,
      newLine: i + 1,
      text: a[i],
    });
  }

  const suffixRows: DiffRow[] = [];
  for (let i = 0; i < suffix; i++) {
    const oldIdx = n - suffix + i;
    const newIdx = m - suffix + i;
    suffixRows.push({
      kind: "context",
      oldLine: oldIdx + 1,
      newLine: newIdx + 1,
      text: a[oldIdx],
    });
  }

  if (midN === 0 && midM === 0) {
    return [...prefixRows, ...suffixRows];
  }

  const limit = Math.min(midN + midM, maxD);
  const offset = limit;
  const v = new Int32Array(2 * limit + 1);
  v.fill(-1);
  v[offset + 1] = 0;

  const trace: Int32Array[] = [];
  let foundD = -1;

  for (let d = 0; d <= limit; d++) {
    const snapshot = new Int32Array(2 * d + 1);
    for (let k = -d; k <= d; k += 2) {
      let x: number;
      if (k === -d || (k !== d && v[offset + k - 1] < v[offset + k + 1])) {
        x = v[offset + k + 1];
      } else {
        x = v[offset + k - 1] + 1;
      }
      let y = x - k;
      while (x < midN && y < midM && midA[x] === midB[y]) {
        x++;
        y++;
      }
      v[offset + k] = x;
      snapshot[k + d] = x;
      if (x >= midN && y >= midM) {
        foundD = d;
        break;
      }
    }
    trace.push(snapshot);
    if (foundD !== -1) break;
  }

  if (foundD === -1) {
    // Fallback when edit distance is too large
    const fallbackMid: DiffRow[] = [];
    for (let i = 0; i < midN; i++) {
      fallbackMid.push({
        kind: "del",
        oldLine: prefix + i + 1,
        newLine: null,
        text: midA[i],
      });
    }
    for (let j = 0; j < midM; j++) {
      fallbackMid.push({
        kind: "add",
        oldLine: null,
        newLine: prefix + j + 1,
        text: midB[j],
      });
    }
    return [...prefixRows, ...fallbackMid, ...suffixRows];
  }

  // Backtrack from (midN, midM) to (0, 0).
  const midRev: DiffRow[] = [];
  let x = midN;
  let y = midM;

  for (let d = foundD; d > 0; d--) {
    const prev = trace[d - 1];
    const k = x - y;
    const prevD = d - 1;
    const getPrev = (kk: number) => (kk < -prevD || kk > prevD ? -1 : prev[kk + prevD]);

    let prevK: number;
    if (k === -d || (k !== d && getPrev(k - 1) < getPrev(k + 1))) {
      prevK = k + 1;
    } else {
      prevK = k - 1;
    }
    const prevX = getPrev(prevK);
    const prevY = prevX - prevK;

    while (x > prevX && y > prevY) {
      midRev.push({
        kind: "context",
        oldLine: prefix + x,
        newLine: prefix + y,
        text: midA[x - 1],
      });
      x--;
      y--;
    }

    if (x === prevX) {
      midRev.push({
        kind: "add",
        oldLine: null,
        newLine: prefix + y,
        text: midB[y - 1],
      });
      y--;
    } else {
      midRev.push({
        kind: "del",
        oldLine: prefix + x,
        newLine: null,
        text: midA[x - 1],
      });
      x--;
    }
  }

  while (x > 0 && y > 0) {
    midRev.push({
      kind: "context",
      oldLine: prefix + x,
      newLine: prefix + y,
      text: midA[x - 1],
    });
    x--;
    y--;
  }

  midRev.reverse();
  return [...prefixRows, ...midRev, ...suffixRows];
}

export function computeUnifiedDiff(
  oldText: string,
  newText: string,
  contextLines = 3,
): UnifiedDiffResult {
  const oldLines = splitDiffLines(oldText);
  const newLines = splitDiffLines(newText);
  const allRows = myersDiffRows(oldLines, newLines);

  let additions = 0;
  let deletions = 0;
  const changedIndices: number[] = [];

  for (let i = 0; i < allRows.length; i++) {
    const kind = allRows[i].kind;
    if (kind === "add") {
      additions++;
      changedIndices.push(i);
    } else if (kind === "del") {
      deletions++;
      changedIndices.push(i);
    }
  }

  const isIdentical = additions === 0 && deletions === 0;
  if (isIdentical) {
    return {
      hunks: [],
      allRows,
      additions: 0,
      deletions: 0,
      isIdentical: true,
      hasCollapsedContext: false,
    };
  }

  // Merge changed ranges with surrounding context lines.
  const ranges: Array<[number, number]> = [];
  for (const idx of changedIndices) {
    const start = Math.max(0, idx - contextLines);
    const end = Math.min(allRows.length - 1, idx + contextLines);
    const last = ranges[ranges.length - 1];
    if (last && start <= last[1] + 1) {
      last[1] = Math.max(last[1], end);
    } else {
      ranges.push([start, end]);
    }
  }

  const hunks: DiffHunk[] = ranges.map(([start, end]) => {
    const rows = allRows.slice(start, end + 1);
    let oldCount = 0;
    let newCount = 0;
    let firstOld: number | null = null;
    let firstNew: number | null = null;

    for (const r of rows) {
      if (r.oldLine !== null) {
        if (firstOld === null) firstOld = r.oldLine;
        oldCount++;
      }
      if (r.newLine !== null) {
        if (firstNew === null) firstNew = r.newLine;
        newCount++;
      }
    }

    const oldStart = oldCount === 0 ? 0 : (firstOld ?? 1);
    const newStart = newCount === 0 ? 0 : (firstNew ?? 1);
    const header = `@@ -${oldStart},${oldCount} +${newStart},${newCount} @@`;
    return { oldStart, oldCount, newStart, newCount, header, rows };
  });

  const shownRows = hunks.reduce((sum, h) => sum + h.rows.length, 0);

  return {
    hunks,
    allRows,
    additions,
    deletions,
    isIdentical: false,
    hasCollapsedContext: shownRows < allRows.length,
  };
}
