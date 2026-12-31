import { describe, expect, it } from "vitest";
import { ago, duration, money, safeUrl, shiftMonth } from "./format";

describe("format", () => {
  it("shows money without hiding small amounts", () => {
    expect(money(0)).toBe("$0.00");
    expect(money(0.004)).toBe("<$0.01");
    expect(money(1234.5)).toBe("$1,235");
    expect(money(1234.5, true)).toBe("$1,234.50");
  });
  it("says how long ago and how long", () => {
    expect(ago(null)).toBe("never");
    expect(ago(Date.now() / 1000 - 10)).toBe("just now");
    expect(ago(Date.now() / 1000 - 3 * 3600)).toBe("3h ago");
    expect(duration(75)).toBe("1m 15s");
    expect(duration(3725)).toBe("1h 02m");
  });
  it("opens only http(s) links", () => {
    expect(safeUrl("https://github.com/x")).toBe("https://github.com/x");
    expect(safeUrl("javascript:alert(1)")).toBeUndefined();
    expect(safeUrl("//evil.example")).toBeUndefined();
  });
  it("moves between months", () => {
    expect(shiftMonth("2026-01", -1)).toBe("2025-12");
    expect(shiftMonth("2026-12", 1)).toBe("2027-01");
  });
});
