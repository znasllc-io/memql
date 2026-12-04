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
