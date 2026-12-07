import { describe, expect, it } from "vitest";
import { nextPriority, reprioritize, sortTiers, tierRole } from "./usenet-tiers";

const p = (id: string, priority: number, extra: Record<string, boolean> = {}) => ({
  id,
  priority,
  backfill: false,
  enabled: true,
  ...extra,
});
const prios = (list: { id: string; priority: number }[]) =>
  Object.fromEntries(list.map((x) => [x.id, x.priority]));

describe("tierRole", () => {
  const list = [p("a", 0), p("b", 0), p("c", 1), p("d", 2, { backfill: true })];
  it("shows the real priority and marks shared tiers", () => {
    expect(tierRole(list[0]!, list, false)).toBe("Priority 0 · Pooled");
    expect(tierRole(list[1]!, list, false)).toBe("Priority 0 · Pooled");
    expect(tierRole(list[2]!, list, false)).toBe("Priority 1");
    expect(tierRole(list[3]!, list, false)).toBe("Backfill");
    expect(tierRole(list[0]!, list, true)).toBe("Shares load");
  });
  it("does not count disabled or backfill servers as pool members", () => {
    const l = [p("a", 0), p("b", 0, { enabled: false }), p("c", 0, { backfill: true })];
    expect(tierRole(l[0]!, l, false)).toBe("Priority 0");
  });
});

describe("sortTiers", () => {
  it("orders by backfill then priority and keeps ties stable", () => {
    const l = [p("x", 1, { backfill: true }), p("b", 1), p("a", 0), p("c", 1)];
    expect(sortTiers(l).map((x) => x.id)).toEqual(["a", "b", "c", "x"]);
  });
});

describe("nextPriority", () => {
  it("is one past the highest regular priority", () => {
    expect(nextPriority([])).toBe(0);
    expect(nextPriority([p("a", 0), p("b", 3), p("c", 9, { backfill: true })])).toBe(4);
  });
});

describe("reprioritize", () => {
  it("does not clobber shared priorities of untouched servers", () => {
    const prev = [p("a", 0), p("b", 0), p("c", 1), p("d", 1)];
    // Drag d above c's tier onto a.
    const next = [p("d", 1), p("a", 0), p("b", 0), p("c", 1)];
    const out = reprioritize(prev, next, "d");
    expect(prios(out)).toEqual({ a: 0, b: 0, c: 1, d: 0 });
  });

  it("joins the tier of the server it is dropped onto when moving down", () => {
    const prev = [p("a", 0), p("b", 1), p("c", 1)];
    const next = [p("b", 1), p("c", 1), p("a", 0)];
    expect(prios(reprioritize(prev, next, "a"))).toEqual({ a: 1, b: 1, c: 1 });
  });

  it("swaps priorities when every server has its own", () => {
    const prev = [p("a", 0), p("b", 1), p("c", 2)];
    const next = [p("b", 1), p("a", 0), p("c", 2)];
    expect(prios(reprioritize(prev, next, "a"))).toEqual({ a: 1, b: 0, c: 2 });
  });

  it("leaves a fixed server's priority alone", () => {
    const prev = [p("a", 0), p("b", 1), p("c", 2)];
    const next = [p("b", 1), p("a", 0), p("c", 2)];
    const out = reprioritize(prev, next, "a", (id) => id === "b");
    expect(prios(out).b).toBe(1);
  });

  it("ignores a move across the backfill boundary", () => {
    const prev = [p("a", 0), p("b", 1, { backfill: true })];
    expect(reprioritize(prev, [prev[1]!, prev[0]!], "b")).toBe(prev);
  });

  it("returns the list unchanged when nothing moved", () => {
    const l = [p("a", 0), p("b", 0)];
    expect(reprioritize(l, l, "a")).toBe(l);
  });
});
