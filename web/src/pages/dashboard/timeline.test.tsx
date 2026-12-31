import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { JobEvent } from "@/lib/types";
import { splitPatch } from "./DiffView";
import { buildTimeline, Timeline } from "./Timeline";

let n = 0;
const ev = (type: string, data: Record<string, unknown>): JobEvent => ({ id: ++n, ts: 1_763_900_000, type, data });

describe("the timeline", () => {
  it("joins results to their calls, merges logs and keeps the plan", () => {
    const t = buildTimeline([
      ev("stage", { stage: "agent", status: "start" }),
      ev("agent.tool", { id: "t1", name: "Bash", command: "npm test" }),
      ev("log", { stream: "git", line: "a" }),
      ev("log", { stream: "git", line: "b" }),
      ev("agent.tool_result", { id: "t1", is_error: false, output: "ok" }),
      ev("agent.tool", { name: "TodoWrite", todos: [{ content: "Write it", status: "in_progress" }] }),
      ev("step", { name: "lint", kind: "cmd", hook: "after_agent", status: "start" }),
      ev("step", { name: "lint", status: "done", exit_code: 0 }),
      ev("stage", { stage: "agent", status: "done" }),
    ]);
    expect(t.stages).toEqual({ agent: "done" });
    expect(t.todos).toEqual([{ content: "Write it", status: "in_progress" }]);
    const tool = t.blocks.find((b) => b.k === "tool");
    expect(tool && tool.k === "tool" && tool.done).toEqual({ error: false, output: "ok" });
    const logs = t.blocks.filter((b) => b.k === "log");
    expect(logs).toHaveLength(1);
    const step = t.blocks.find((b) => b.k === "step");
    expect(step && step.k === "step" && step.status).toBe("done");
  });

  it("shows untrusted text as text", () => {
    const { blocks } = buildTimeline([ev("agent.text", { text: "<img src=x onerror=alert(1)> **hi**" })]);
    const { container } = render(<Timeline blocks={blocks} loaded />);
    expect(container.querySelector("img")).toBeNull();
    expect(screen.getByText("<img src=x onerror=alert(1)> **hi**")).toBeTruthy();
  });

  it("says when nothing happened yet", () => {
    render(<Timeline blocks={[]} loaded />);
    expect(screen.getByText("No activity recorded yet.")).toBeTruthy();
  });
});

describe("the diff", () => {
  it("splits a patch into files with counts", () => {
    const files = splitPatch(
      ["diff --git a/a.py b/a.py", "index 1..2 100644", "--- a/a.py", "+++ b/a.py", "@@ -1 +1,2 @@", " x", "+y", "-z", "diff --git a/b.md b/b.md", "+new"].join("\n"),
    );
    expect(files.map((f) => [f.name, f.added, f.removed])).toEqual([["a.py", 1, 1], ["b.md", 1, 0]]);
  });
});
