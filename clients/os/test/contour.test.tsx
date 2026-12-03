import { requestedStage } from "../contour/investigations";
import { describe, expect, it, vi } from "vitest";
import {
  checkedScene,
  compose,
  contentOf,
  shapeHash,
  toolsOf,
} from "../contour/scene";
import { Journey, intervals } from "../contour/navigation";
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
  it("groups only the selected time interval and preserves its highest attention state", () => {
    const work = [
      {
        id: "r1",
        name: "Release",
        date: "2026-11-04T11:01:00",
        state: "failure",
        status: 2,
      },
      {
        id: "r2",
        name: "Previous",
        date: "2026-11-03T11:01:00",
        state: "completed",
        status: 0,
      },
    ];
    expect(intervals(work, ["2026", "11", "04"])).toEqual([
      { key: "11", rows: [work[0]], status: 2 },
    ]);
    expect(intervals(work, ["2026", "12"])).toEqual([]);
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
