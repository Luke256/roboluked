import { describe, expect, it } from "vite-plus/test";
import { tokenizeLines } from "./highlight.ts";

describe("tokenizeLines", () => {
  it("highlights JSON object keys distinctly from string values, numbers, and constants", () => {
    const json = `{
  "id": "weather_check",
  "timeout_seconds": 60,
  "enabled": true,
  "note": null
}`;
    const lines = tokenizeLines(json, "json");
    expect(lines).toHaveLength(6);

    const idLine = lines[1];
    expect(idLine.find((t) => t.text === '"id"')?.type).toBe("property");
    expect(idLine.find((t) => t.text === '"weather_check"')?.type).toBe("string");

    const numLine = lines[2];
    expect(numLine.find((t) => t.text === '"timeout_seconds"')?.type).toBe("property");
    expect(numLine.find((t) => t.text === "60")?.type).toBe("number");

    const boolLine = lines[3];
    expect(boolLine.find((t) => t.text === "true")?.type).toBe("constant");

    const nullLine = lines[4];
    expect(nullLine.find((t) => t.text === "null")?.type).toBe("constant");
  });

  it("highlights Python keywords, functions, decorators, comments, and multiline strings", () => {
    const py = `# header comment
@decorator
def fetch(url: str) -> None:
    """line 1
    line 2"""
    print(f"ok: {url}", 42, True)`;
    const lines = tokenizeLines(py, "python");
    expect(lines).toHaveLength(6);

    expect(lines[0]).toEqual([{ type: "comment", text: "# header comment" }]);
    expect(lines[1]).toEqual([{ type: "decorator", text: "@decorator" }]);

    expect(lines[2].find((t) => t.text === "def")?.type).toBe("keyword");
    expect(lines[2].find((t) => t.text === "fetch")?.type).toBe("function");
    expect(lines[2].find((t) => t.text === "str")?.type).toBe("builtin");
    expect(lines[2].find((t) => t.text === "None")?.type).toBe("constant");

    // Multiline triple-quoted string spans lines 3 and 4
    expect(lines[3].find((t) => t.text.includes('"""line 1'))?.type).toBe("string");
    expect(lines[4].find((t) => t.text.includes('line 2"""'))?.type).toBe("string");

    expect(lines[5].find((t) => t.text === "print")?.type).toBe("builtin");
    expect(lines[5].find((t) => t.text === 'f"ok: {url}"')?.type).toBe("string");
    expect(lines[5].find((t) => t.text === "42")?.type).toBe("number");
    expect(lines[5].find((t) => t.text === "True")?.type).toBe("constant");
  });
});
