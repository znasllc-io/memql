import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { conversationNeighbors, singleStop, type RailStops } from "../src/journeyRail";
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

  it("starts each directory on its own first stop and keeps every time browser outside those rails", () => {
    const journey = new Journey({ type: "time", path: [] });
    const bind = (local: RailStops) => journey.rail.forVisit(journey.positions, journey.index,
      (step) => journey.at(step), (place, id) => journey.push(place, id)).bind(local, "Current view");
    expect(bind(singleStop("Hive")).count).toBe(0);
    journey.push({ type: "time", path: ["2026"] });
    expect(bind(singleStop("Year")).count).toBe(0);
    journey.push({ type: "time", presentation: "calendar", path: ["2026", "12"] });
    expect(bind(singleStop("Month")).count).toBe(0);
    journey.push({ type: "calendar", month: "2026-12" });
    expect(bind(singleStop("Calendar")).count).toBe(0);
    journey.push({ type: "apps" });
    expect(labels(bind(singleStop("Apps")))).toEqual(["Apps"]);
    journey.push({ type: "context", app: "fleet" });
    expect(labels(bind(singleStop("Fleet")))).toEqual(["Apps", "Fleet"]);
    journey.push({ type: "settings" });
    const settings = bind(directory(0, ["Appearance", "Workspace"]));
    expect(settings.active).toBe(0);
    expect(labels(settings)).toEqual(["Appearance", "Workspace"]);
    journey.at(5);
    expect(labels(bind(singleStop("Fleet")))).toEqual(["Apps", "Fleet"]);
  });

  it("reopens the last daily detail and its original position after discarding that browser branch", () => {
    const journey = new Journey({ type: "time", path: [] });
    const bind = (label: string) => journey.rail.forVisit(journey.positions, journey.index,
      (step) => journey.at(step), (place, id) => journey.push(place, id)).bind(singleStop(label), label);
    const settings = { type: "settings", goalId: "daily-settings" } as const;
    journey.push(settings);
    const saved = journey.positions[1]!;
    saved.appearanceDraft = "dark";
    const workspace: Place = { ...settings, search: "services", start: 3 };
    journey.replace(settings, workspace, true);
    bind("Workspace");
    journey.push(plan);
    const detail = journey.positions[2]!;
    detail.resultOffset = 4;
    bind("Plan");
    journey.at(0);
    journey.push({ type: "apps", goalId: "daily-apps" });
    expect(labels(bind("Apps"))).toEqual(["Apps"]);
    journey.push(settings);
    expect(journey.entries[journey.index]).toMatchObject(plan);
    expect(journey.positions[journey.index]).toBe(detail);
    expect(journey.settingsAppearanceOwner).toBe(saved);
    const rail = bind("Plan");
    expect(labels(rail)).toEqual(["Workspace", "Plan"]);
    rail.at(0).open();
    expect(journey.entries[journey.index]).toMatchObject(workspace);
    expect(journey.positions[journey.index]).toBe(saved);
    journey.push({ type: "settings", goalId: "tomorrow" });
    expect(journey.positions[journey.index]).not.toBe(saved);
    expect(labels(bind("Next day"))).toEqual(["Next day"]);
    const afterReload = new Journey({ type: "time", path: [] });
    afterReload.push(workspace);
    expect(afterReload.entries[1]).toMatchObject({ goalId: "daily-settings", search: "services", start: 3 });
    expect(afterReload.positions[1]?.appearanceDraft).toBeUndefined();
  });

  it("uses a newer authoritative directory snapshot while preserving local uncommitted choices", () => {
    const journey = new Journey({ type: "time", path: [] });
    const directory: Place = { type: "settings", goalId: "same-day" };
    journey.push(directory);
    const root = journey.positions[1]!;
    const key = journey.rail.viewKey(root);
    root.appearanceDraft = "dark";
    root.resultOffset = 8;
    journey.push(plan);
    journey.push({ type: "time", path: ["2026"] });
    journey.push({ ...directory, search: "Workspace", start: 3 }, undefined, true);
    expect(journey.entries[journey.index]).toMatchObject({ type: "settings", search: "Workspace", start: 3 });
    expect(journey.positions[journey.index]).toBe(root);
    expect(journey.rail.viewKey(root)).not.toBe(key);
    expect(root.appearanceDraft).toBe("dark");
    expect(root.resultOffset).toBeUndefined();
    const bound = journey.rail.forVisit(journey.positions, journey.index, vi.fn(), vi.fn())
      .bind(singleStop("Updated directory"), "Settings");
    expect(labels(bound)).toEqual(["Updated directory"]);
    expect(journey.at(1)).toMatchObject({ search: "Workspace", start: 3 });
  });

  it("returns a directory to its latest Hive visit even when opened from another app", async () => {
    const { result } = renderHook(() => useJourney({ type: "time", path: [] }));
    const day: Place = { type: "time", path: ["2026", "12", "04"] };
    act(() => result.current.push(day));
    act(() => result.current.push({ type: "apps" }));
    act(() => result.current.push({ type: "settings" }));
    act(() => result.current.backToHive());
    await waitFor(() => expect(result.current.place).toEqual(day));
    expect(history.state.step).toBe(1);
  });

  it("opens the Hive in place when a directory has no previous Hive visit", () => {
    const { result } = renderHook(() => useJourney({ type: "settings" }));
    act(() => result.current.backToHive());
    expect(result.current.place).toEqual({ type: "time", path: [] });
    expect(result.current.index).toBe(0);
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

it("resumes the same Ask conversation beyond a result and jumps to its exact earlier visit", () => {
  const first = {type:"session", receiptId:"receipt", id:"saved"} as const;
  const journey = new Journey(first);
  const route = (go = vi.fn()) => journey.rail.forVisit(journey.positions, journey.index, go, vi.fn());
  const segment = (name: string, conversation = "saved") => ({
    active: 0, count: 1, at: () => ({key: name, description: name, conversation, open: vi.fn()}),
  });
  route().bind(segment("turn-1"), "Ask");
  journey.push({type:"result", app:"example", tool:"details", data:[], schema:{}, path:"root", label:"Result", receiptId:"receipt"});
  route().bind(singleStop("Result"), "Read");
  journey.continueConversation({...first}, "turn-2", "turn-3");
  expect(journey.positions[0]?.conversationWindow).toEqual({last:"turn-2"});
  expect(journey.positions[2]?.conversationWindow).toEqual({first:"turn-3"});
  const go = vi.fn();
  const latest = route(go).bind(segment("turn-3"), "Ask");
  expect(labels(latest)).toEqual(["turn-1","Result","turn-3"]);
  const links = conversationNeighbors(latest);
  expect(links.next).toBeUndefined();
  links.previous!();
  expect(go).toHaveBeenCalledWith(0);
  journey.at(0);
  const earlier = route(go).bind(segment("turn-1"), "Ask");
  expect(conversationNeighbors(earlier).previous).toBeUndefined();
  conversationNeighbors(earlier).next!();
  expect(go).toHaveBeenLastCalledWith(2);
  journey.at(2);
  route().bind(segment("turn-3"), "Ask");
  journey.push({type:"session", receiptId:"fresh"});
  expect(conversationNeighbors(route().bind(segment("new", "unrelated"), "Ask"))).toEqual({});
});
