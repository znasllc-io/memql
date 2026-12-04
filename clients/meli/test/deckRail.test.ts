import { expect, it, vi } from "vitest";
import { deckRail, type RailMemory } from "../src/deckRail";
import type { ChoiceDeck, ChoiceDeckTrail } from "../src/choiceDeck";

it("retains only measured starts per scope until its fit policy, authority or viewport changes", () => {
  const memory: RailMemory = { signature: "", pages: new Map() };
  const groups = [
    { id: "all", label: "All apps", start: 4, open: vi.fn() },
    { id: "search", label: "Search “Fleet”", start: 0, open: vi.fn() },
  ];
  const deck: ChoiceDeck = {
    noun: "apps",
    choices: { layout: "grid", items: [] },
    start: 0,
    controls: [],
    selectStart: vi.fn(),
  };
  const trail = (active: number): ChoiceDeckTrail => ({
    authorityKey: "authorized",
    active,
    groups,
  });
  deckRail({ ...deck, trail: trail(0) }, [0, 2, 4], 2, memory, "first layout");
  const filtered = deckRail(
    { ...deck, trail: trail(1) },
    [0],
    0,
    memory,
    "first layout",
  );
  expect([filtered.active, filtered.count]).toEqual([3, 4]);
  filtered.at(1).open();
  expect(groups[0]!.open).toHaveBeenLastCalledWith(2);
  const replaced = deckRail(
    { ...deck, trail: trail(1) },
    [0],
    0,
    memory,
    "new dimensions or authorization",
  );
  expect([replaced.active, replaced.count]).toEqual([1, 2]);
  replaced.at(0).open();
  expect(groups[0]!.open).toHaveBeenLastCalledWith(4);
  expect(memory.pages.has("all")).toBe(false);
});

it("inserts a destination after its source page and keeps the surrounding revisions and searches reachable", () => {
  const memory: RailMemory = { signature: "", pages: new Map() };
  const groups: ChoiceDeckTrail["groups"] = ["original", "revision", "later", "workspace"].map((id) => ({
    id, label: id, start: 0, open: vi.fn(),
  }));
  groups[3]!.after = { group: "original", start: 3 };
  groups.push({ id: "operations-revision", label: "Workspace layout", start: 0, open: vi.fn(),
    after: { group: "workspace" } });
  const deck = (active: number): ChoiceDeck => ({
    choices: { layout: "stack", items: [] }, noun: "Settings", start: 0,
    selectStart: vi.fn(), controls: [], trail: { authorityKey: "allowed", active, groups },
  });
  deckRail(deck(0), [0, 2, 4], 1, memory, "fit");
  const opened = deckRail(deck(3), [0, 1], 0, memory, "fit");
  expect(Array.from({ length: opened.count }, (_, i) => opened.at(i).key)).toEqual([
    "original/0", "original/2", "workspace/0", "workspace/1", "operations-revision/0",
    "original/4", "revision/0", "later/0",
  ]);
  opened.at(opened.active - 1).open();
  expect(groups[0]!.open).toHaveBeenCalledWith(2);
});
