import { expect, it, vi } from "vitest";
import { deckRail } from "../src/deckRail";
import type { ChoiceDeck, ChoiceDeckTrail } from "../src/choiceDeck";

const root: ChoiceDeck = { noun:"Settings", choices:{layout:"stack",items:[]},
  controls:[], start:0, selectStart:vi.fn() };

it("keeps one logical stop per group and restores its own saved scroll offset", () => {
  expect(deckRail(root).count).toBe(1);
  const groups: ChoiceDeckTrail["groups"] = ["search-0","conversation","search-1","workspace"].map(id => ({
    id, label:id, start:4, open:vi.fn(),
  }));
  groups[3]!.after = {group:"search-0/layout-01988f00-0213-40a4-8ab9-000000000000", start:3};
  const rail = deckRail({...root, trail:{active:3,groups,authorityKey:"bound"}});
  expect(Array.from({length:rail.count}, (_,i)=>rail.at(i).key)).toEqual(["search-0","workspace","conversation","search-1"]);
  expect(rail.active).toBe(1);
  rail.at(0).open();
  expect(groups[0]!.open).toHaveBeenCalledWith();
});
