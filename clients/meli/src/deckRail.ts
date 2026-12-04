import type { ChoiceDeck } from "./choiceDeck";

export interface RailMemory {
  signature: string;
  pages: Map<string, number[]>;
}

// Keep only fitted starts, never copy records into the search history.
export function deckRail(
  deck: ChoiceDeck,
  starts: number[],
  active: number,
  memory: RailMemory,
  signature: string,
) {
  if (memory.signature !== signature) {
    memory.signature = signature;
    memory.pages.clear();
  }
  const trail = deck.trail;
  const current = trail?.groups[trail.active];
  if (!trail || !current)
    return {
      active,
      count: starts.length,
      at: (i: number) => ({
        key: "page/" + starts[i],
        description: undefined as string | undefined,
        open: () => {
          if (i !== active) deck.selectStart(starts[i]!);
        },
      }),
    };

  memory.pages.set(current.id, starts);
  const existing = new Set(trail.groups.map((group) => group.id));
  for (const id of memory.pages.keys())
    if (!existing.has(id)) memory.pages.delete(id);
  // Split only the range that contains a drill-in source. A large directory
  // still stores one range per group plus one per insertion, not one per row.
  type Part = { group: typeof current; starts: number[]; from: number; to: number };
  const parts: Part[] = [];
  for (const group of trail.groups) {
    const pages = memory.pages.get(group.id) ?? [group.start];
    const part = { group, starts: pages, from: 0, to: pages.length };
    const after = group.after;
    if (after) {
      const parent = parts.find((p) => p.group.id === after.group);
      if (parent) {
        const next = parent.starts.findIndex((start) => start > (after.start ?? Infinity));
        const page = Math.max(0, (next < 0 ? parent.starts.length : next) - 1);
        const at = parts.findIndex((p) => p.group === parent.group && p.from <= page && page < p.to);
        const split = parts[at]!;
        parts.splice(at, 1, { ...split, to: page + 1 }, part,
          ...(page + 1 < split.to ? [{ ...split, from: page + 1 }] : []));
        continue;
      }
    }
    parts.push(part);
  }
  let position = 0, count = 0;
  for (const part of parts) {
    if (part.group.id === current.id && part.from <= active && active < part.to)
      position = count + active - part.from;
    count += part.to - part.from;
  }
  return {
    active: position,
    count,
    at: (i: number) => {
      let offset = i;
      for (const part of parts) {
        if (offset < part.to - part.from) {
          const index = part.from + offset;
          const start = part.starts[index]!;
          return {
            key: part.group.id + "/" + start,
            description:
              part.group.label +
              (part.starts.length > 1
                ? " · Page " + (index + 1) + " of " + part.starts.length
                : ""),
            open: () => {
              if (current.id !== part.group.id) part.group.open(start);
              else if (start !== starts[active]) deck.selectStart(start);
            },
          };
        }
        offset -= part.to - part.from;
      }
      throw new RangeError("Page indicator outside the collection history");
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
