import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { singleStop, type RailStops } from "../src/journeyRail";
import { Journey, useJourney, type Place } from "../src/navigation";

const read = {
  type: "operation",
  app: "settings",
  tool: "externalConnectionsMine",
} as const;
const plan = {
  type: "operation",
  app: "settings",
  tool: "disconnectExternalConnection",
} as const;
const labels = (rail: RailStops) =>
  Array.from({ length: rail.count }, (_, i) => rail.at(i).description);

function directory(active: number, keys: string[], open = vi.fn()) {
  return {
    active,
    count: keys.length,
    at: (i: number) => ({
      key: keys[i]!,
      description: keys[i],
      open: () => open(i),
    }),
  };
}

describe("operation branches on the journey rail", () => {
  it("anchors siblings to the initiating page, restores displaced actions and reuses their rail identities", () => {
    const journey = new Journey({ type: "settings" });
    const keys = ["appearance", "workspace/0", "workspace/3", "later layout"];
    const bind = (local: RailStops) =>
      journey.rail
        .forVisit(
          journey.positions,
          journey.index,
          (step) => journey.at(step),
          (place, visit) => journey.push(place, visit),
        )
        .bind(local, "Settings");
    bind(directory(2, keys));
    journey.positions[0]!.resultOffset = 84;
    journey.positions[0]!.receipt = { key: "settings0", offset: 50, intro: 34 };
    journey.push(read);
    expect(journey.push(read)).toBe(1);
    const first = bind(singleStop("Read connections"));
    const readKey = first.at(first.active).key;
    expect(labels(first)).toEqual([
      ...keys.slice(0, 3),
      "Read connections",
      "later layout",
    ]);
    first.at(first.active - 1).open();
    expect(journey.index).toBe(0);
    const restoreSource = vi.fn();
    bind(directory(0, keys, restoreSource));
    expect(restoreSource).toHaveBeenCalledWith(2);
    bind(directory(2, keys));
    journey.positions[0]!.resultOffset = 237;
    journey.positions[0]!.receipt = {
      key: "settings0",
      offset: 203,
      intro: 34,
    };
    journey.push(plan);
    const branches = bind(singleStop("Plan a disconnect"));
    expect(labels(branches)).toEqual([
      ...keys.slice(0, 3),
      "Plan a disconnect",
      "Read connections",
      "later layout",
    ]);
    expect(branches.at(branches.active - 1).description).toBe("workspace/3");
    expect(
      journey.entries.map((p) => p.type === "operation" && p.tool),
    ).not.toContain(read.tool);

    branches.at(branches.active + 1).open();
    expect(journey.entries[journey.index]).toMatchObject(read);
    const revisit = bind(singleStop("Read connections"));
    expect(revisit.at(revisit.active).key).toBe(readKey);
    expect(journey.positions[journey.index]!.operation).toBeUndefined();
    expect(journey.positions[0]!.resultOffset).toBe(237);
    revisit.at(2).open();
    expect(journey.positions[0]!.resultOffset).toBe(84);
    expect(journey.positions[0]!.receipt?.offset).toBe(50);
    bind(directory(2, keys));
    journey.push(read);
    const repeated = bind(singleStop("Read connections"));
    expect(repeated.at(repeated.active).key).toBe(readKey);
    expect(labels(repeated)).toEqual([
      ...keys.slice(0, 3),
      "Read connections",
      "Plan a disconnect",
      "later layout",
    ]);
  });

  it("uses a stop key after the originating page moves and drops detached data-only results", () => {
    const journey = new Journey({ type: "settings" });
    const bind = (local: RailStops) =>
      journey.rail
        .forVisit(
          journey.positions,
          journey.index,
          (step) => journey.at(step),
          (place, id) => journey.push(place, id),
        )
        .bind(local, "Settings");
    bind(directory(1, ["appearance", "workspace/3"]));
    journey.push(read);
    bind(singleStop("Read"));
    const record: Place = {
      type: "result",
      app: "settings",
      tool: read.tool,
      label: "Private row",
      data: { value: "one response" },
      path: "root/record",
      schema: {},
    };
    journey.push(record);
    bind(singleStop("Private row"));
    journey.at(0);
    const shifted = ["appearance", "earlier revision", "workspace/3"];
    bind(directory(2, shifted));
    journey.push(plan);
    const result = bind(singleStop("Plan"));
    expect(labels(result)).toEqual([...shifted, "Plan", "Read"]);
    expect(journey.entries).not.toContain(record);
    result.at(2).open();
    const restore = vi.fn();
    bind(directory(0, shifted, restore));
    expect(restore).toHaveBeenCalledWith(2);
  });

  it("reopens an archived app directory and context from addresses and drops work creation routes", () => {
    const journey = new Journey({ type: "time", path: [] });
    const bind = (local: RailStops) =>
      journey.rail
        .forVisit(
          journey.positions,
          journey.index,
          (step) => journey.at(step),
          (place, id) => journey.push(place, id),
        )
        .bind(local, "Your Hive");
    bind(singleStop("Your Hive"));
    journey.push({ type: "apps" });
    const apps = journey.entries[1]!;
    const searched = { type: "apps" as const, search: "fleet", start: 3 };
    journey.replace(apps, searched, true);
    bind(singleStop("Apps"));
    journey.push({ type: "context", app: "fleet", topic: "Explore records" });
    bind(singleStop("Fleet"));
    journey.push({ type: "session", draftSeed: "start a task" });
    bind(singleStop("Draft work"));
    journey.at(0);
    bind(singleStop("Your Hive"));
    journey.push({ type: "settings" });
    const settings = bind(singleStop("Settings"));
    expect(labels(settings)).toEqual([
      "Your Hive",
      "Settings",
      "Apps",
      "Fleet",
    ]);
    settings.at(3).open();
    expect(journey.entries[journey.index]).toMatchObject({
      type: "context",
      app: "fleet",
      topic: "Explore records",
    });
    const fleet = bind(singleStop("Fleet"));
    fleet.at(2).open();
    expect(journey.entries[journey.index]).toMatchObject(searched);
    expect(journey.entries.some((page) => page.type === "session")).toBe(false);
  });

  it("maintains native Back and Forward after pushing from a rail return and restoring its old sibling", async () => {
    const { result } = renderHook(() => useJourney({ type: "settings" }));
    const bind = (local: RailStops) =>
      result.current.rail.bind(local, "Settings");
    bind(singleStop("Workspace"));
    act(() => result.current.push(read));
    const first = bind(singleStop("Read"));
    act(() => first.at(0).open());
    await waitFor(() => expect(result.current.index).toBe(0));
    bind(singleStop("Workspace"));
    act(() => result.current.push(plan));
    const other = bind(singleStop("Plan"));
    act(() => other.at(2).open());
    expect(result.current.place).toMatchObject(read);
    expect(result.current.index).toBe(2);
    bind(singleStop("Read"));
    act(() => history.back());
    await waitFor(() => expect(result.current.place).toMatchObject(plan));
    act(() => history.forward());
    await waitFor(() => expect(result.current.place).toMatchObject(read));
    expect(history.state.step).toBe(2);
  });
});
