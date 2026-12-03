import { requestedStage } from "../contour/investigations";
import { describe, expect, it, vi } from "vitest";
import {
  checkedScene,
  compose,
  contentOf,
  shapeHash,
  toolsOf,
} from "../contour/scene";
import { Journey, datePath, intervals, showsSessions, statusOf, workDetail } from "../contour/navigation";
import { fetchScene } from "../contour/data";
import { webcrypto } from "node:crypto";

describe("runtime-generated canvas", () => {
  it("renders a newly discovered context, a relation in its data, and restores the originating session", async () => {
    const tools: unknown[] = [];
    const manual = { tools };
    expect(toolsOf(manual)).toEqual([]);
    tools.push({
      name: "observatoriesInRegion",
      tags: ["app:observatory", "kind:query"],
      inputs: {
        properties: {
          request: {
            type: "object",
            properties: { region: { type: "string" } },
          },
        },
      },
      outputs: {
        type: "array",
        items: {
          type: "object",
          properties: {
            station: { type: "string" },
            instruments: { type: "array" },
          },
        },
      },
    });
    const tool = toolsOf(manual)[0]!;
    expect(tool.app).toBe("observatory");
    expect(tool.input.properties).toEqual({ region: { type: "string" } });
    const origin = { type: "session", id: "current" } as const,
      trail = new Journey(origin);
    const result = {
      type: "result",
      app: tool.app,
      tool: tool.name,
      schema: tool.output,
      data: [
        {
          station: "Cerro",
          instruments: [{ name: "Astrograph" }],
          accessToken: "redact",
        },
      ],
      label: "Observatories",
      path: "root",
    } as const;
    trail.push(result);
    const data = contentOf(result.data, tool.output),
      scene = compose(data);
    expect(scene?.fields).toEqual(["station", "instruments"]);
    expect(scene?.parts).toContainEqual({
      type: "relations",
      fields: ["instruments"],
    });
    trail.push({
      ...result,
      path: "root/instruments",
      data: result.data[0].instruments,
    });
    expect(trail.at(1)).toBe(result);
    expect(trail.at(0)).toBe(origin);
  });
  it("checks every stored field against this result and permits an agent-selected composition", () => {
    const data = contentOf([{ stage: "test", state: "failed", duration: 45 }]);
    const proposed = {
      version: 1,
      kind: "collection",
      fields: ["state", "duration"],
      accent: "blue",
      parts: [
        { type: "metrics", fields: ["duration"] },
        { type: "status", fields: ["state"] },
      ],
    };
    expect(compose(data, [], proposed)).toEqual(proposed);
    expect(
      checkedScene(
        { ...proposed, parts: [{ type: "summary", fields: ["stage"] }] },
        data.fields,
      ),
    ).toBeNull();
    expect(
      checkedScene({ ...proposed, fields: ["foreignField"] }, data.fields),
    ).toBeNull();
    const first = compose(data)!;
    expect(compose(data, [first])).not.toEqual(first);
  });
  it("reuses a data-free shape across different records and rejects a cached field removed from the schema", async () => {
    vi.stubGlobal("crypto", webcrypto);
    try {
      const one = contentOf([{ name: "alpha", height: 15 }]),
        two = contentOf([{ name: "beta", height: 2 }]);
      expect(await shapeHash("measure", {}, one)).toBe(
        await shapeHash("measure", {}, two),
      );
      const request = vi
        .fn()
        .mockResolvedValueOnce({
          scene: {
            version: 1,
            kind: "collection",
            fields: ["retired"],
            accent: "blue",
          },
          rejected: [],
        })
        .mockResolvedValueOnce(null);
      const resolved = await fetchScene(
        request,
        "measure",
        {},
        two,
        new AbortController().signal,
      );
      expect(resolved.spec?.fields).toContain("height");
      expect(request.mock.calls[1]?.[1]).toBe("PUT");
      expect(JSON.stringify(request.mock.calls[1]?.[2])).not.toContain("beta");
    } finally {
      vi.unstubAllGlobals();
    }
  });
  it("opens a day as separate chronological work items and offers hour drill-down", () => {
    const make = (id: string, time: string, status: number, state: string) => ({
      id, name: id, date: "2026-11-04T" + time, status, state, context: "Pipelines",
    });
    const work = [
      make("earlier", "11:01:00", 0, "succeeded"),
      make("newest", "18:03:00", 2, "failure"),
      make("same-hour", "11:31:00", -1, ""),
      { ...make("yesterday", "11:00:00", 1, "running"), date: "2026-11-03T11:00:00" },
      { ...make("undated", "11:00:00", -1, ""), date: "" },
    ];
    const day = datePath(new Date(work[0]!.date)).slice(0, 3);
    const leafIDs = ["newest", "same-hour", "earlier"];
    expect(showsSessions(day)).toBe(true);
    expect(intervals(work, day).map(b => b.key)).toEqual(leafIDs);
    expect(intervals(work, day).map(b => b.rows.length)).toEqual([1, 1, 1]);
    const buckets = intervals(work, day, true);
    expect(buckets.map(b => b.key)).toEqual(["18", "11"]);
    expect(buckets[0]?.status).toBe(2);
    expect(buckets[1]?.status).toBe(-1);
    expect(showsSessions([...day, "11"])).toBe(true);
    expect(intervals(work, [...day, "11"]).map(b => b.key)).toEqual(leafIDs.slice(1));
    expect(intervals(work, ["2026", "12"])).toEqual([]);
    expect(intervals(work, [])[0]?.rows).toHaveLength(4);
    expect(intervals(work, ["2026", "11"]).map(b => b.key)).toEqual(["04", "03"]);
    expect(workDetail(work[1]!)).toContain("Pipelines · failure · ");
    expect(workDetail(work[2]!)).not.toMatch(/complete|succeeded/i);
    expect(statusOf("")).toBe(-1);
    expect(statusOf("succeeded")).toBe(0);
  });
  it("returns to the exact day or hour that opened a session", () => {
    const day = ["2026", "11", "04"];
    const journey = new Journey({ type: "time", path: [] });
    const sessions = journey.push({ type: "time", path: day });
    const grouped = journey.push({ type: "time", path: day, byHour: true });
    const hour = journey.push({ type: "time", path: [...day, "11"] });
    journey.push({ type: "session", id: "selected" });
    expect(journey.at(hour)).toEqual({ type: "time", path: [...day, "11"] });
    expect(journey.at(grouped)).toEqual({ type: "time", path: day, byHour: true });
    expect(journey.at(sessions)).toEqual({ type: "time", path: day });
    journey.push({ type: "session", id: "other" });
    expect(journey.at(sessions)).toEqual({ type: "time", path: day });
  });
});

describe("stage requests", () => {
  it("accepts one exact-stage investigation without broadening it to repair or standing consent", () => {
    const stages = ["Integration tests", "Build packages"];
    expect(
      requestedStage("Can you check why integration tests failed?", stages),
    ).toBe("Integration tests");
    for (const words of [
      "Why did integration tests fail and then repair them?",
      "Always investigate integration tests",
      "Investigate all failures",
      "Investigate integration tests and build packages",
    ])
      expect(requestedStage(words, stages)).toBeNull();
  });
});

import {
  effectiveAccessScope,
  setEffectiveCapabilities,
  clearEffectiveCapabilities,
} from "../src/system/roles";
it("preserves a session across equal grant rereads and clears it after an organization grant changes", () => {
  try {
    const a = { verb: "read", resource: "app:test", effect: "allow" as const };
    setEffectiveCapabilities([a], [{ ...a, accountId: "one" }]);
    const initial = effectiveAccessScope();
    setEffectiveCapabilities([a], [{ ...a, accountId: "one" }]);
    expect(effectiveAccessScope()).toBe(initial);
    setEffectiveCapabilities([a], [{ ...a, accountId: "two" }]);
    expect(effectiveAccessScope()).not.toBe(initial);
  } finally {
    clearEffectiveCapabilities();
  }
});
