import { describe, expect, it } from "vite-plus/test";
import { computeUnifiedDiff } from "./diff.ts";

describe("computeUnifiedDiff", () => {
  it("represents a newly added file as all additions with a single hunk", () => {
    const res = computeUnifiedDiff("", "line1\nline2\nline3\n");
    expect(res.isIdentical).toBe(false);
    expect(res.additions).toBe(3);
    expect(res.deletions).toBe(0);
    expect(res.hunks).toHaveLength(1);
    expect(res.hunks[0].header).toBe("@@ -0,0 +1,3 @@");
    expect(res.hunks[0].rows.map((r) => [r.kind, r.oldLine, r.newLine, r.text])).toEqual([
      ["add", null, 1, "line1"],
      ["add", null, 2, "line2"],
      ["add", null, 3, "line3"],
    ]);
  });

  it("produces minimal unified hunks with context around edits", () => {
    const oldLines = Array.from({ length: 15 }, (_, i) => `row ${i + 1}`);
    const newLines = [...oldLines];
    newLines[7] = "row 8 updated";

    const res = computeUnifiedDiff(oldLines.join("\n") + "\n", newLines.join("\n") + "\n", 2);
    expect(res.isIdentical).toBe(false);
    expect(res.additions).toBe(1);
    expect(res.deletions).toBe(1);
    expect(res.hasCollapsedContext).toBe(true);
    expect(res.hunks).toHaveLength(1);
    expect(res.hunks[0].header).toBe("@@ -6,5 +6,5 @@");
    expect(res.hunks[0].rows.map((r) => r.kind)).toEqual([
      "context",
      "context",
      "del",
      "add",
      "context",
      "context",
    ]);
  });

  it("detects identical files", () => {
    const res = computeUnifiedDiff("a\nb\n", "a\nb\n");
    expect(res.isIdentical).toBe(true);
    expect(res.additions).toBe(0);
    expect(res.deletions).toBe(0);
    expect(res.hunks).toHaveLength(0);
  });
});
