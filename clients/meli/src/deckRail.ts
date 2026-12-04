import type { ChoiceDeck } from "./choiceDeck";
import { singleStop } from "./journeyRail";

// A saved drill-in may still name a version that used to occupy its own stop.
export function directorySourceGroup(id: string) {
  return id.replace(/^(search-\d+)\/layout-[a-f0-9-]+(?:-source)?$/, "$1");
}

// Fitted pages are positions within a group. Only logical destinations and
// conversation stops belong to the right rail.
export function deckRail(deck: ChoiceDeck) {
  const trail = deck.trail;
  const current = trail?.groups[trail.active];
  if (!trail || !current) return singleStop(deck.noun);
  const groups: typeof trail.groups = [];
  for (const group of trail.groups) {
    const owner = group.after && directorySourceGroup(group.after.group);
    const anchor = owner === undefined ? undefined : groups.findIndex(g => g.id === owner);
    if (anchor !== undefined && anchor >= 0) groups.splice(anchor + 1, 0, group);
    else groups.push(group);
  }
  return {
    active: groups.indexOf(current),
    count: groups.length,
    at: (i: number) => {
      const group = groups[i]!;
      return { key: group.id, description: group.label, open: () => {
        if (group !== current) group.open();
      } };
    },
  };
}

export interface RailGeometry {
  x: number;
  y: number;
  step: number;
  neighbors: number;
  active: number;
  count: number;
}

export function railGeometry(
  x: number, y: number, top: number, bottom: number,
  active: number, count: number,
): RailGeometry | undefined {
  if (count < 2) return undefined;
  const room = Math.max(0, Math.min(y - top, bottom - y));
  // Each visible stop owns a complete touch target. A short viewport can
  // show fewer neighbors while the gutter extends beside the footer.
  const neighbors = Math.min(2, Math.max(0, Math.floor((room - 22) / 44)));
  const step = room >= 22 ? 44 : 0;
  return { x, y, step, neighbors, active, count };
}
