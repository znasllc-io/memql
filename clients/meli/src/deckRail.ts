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
  const parts = trail.groups.map((group) => ({
    group,
    starts: memory.pages.get(group.id) ?? [group.start],
  }));
  const position =
    active +
    parts
      .slice(0, trail.active)
      .reduce((sum, part) => sum + part.starts.length, 0);
  return {
    active: position,
    count: parts.reduce((sum, part) => sum + part.starts.length, 0),
    at: (i: number) => {
      let offset = i;
      for (const part of parts) {
        if (offset < part.starts.length) {
          const start = part.starts[offset]!;
          return {
            key: part.group.id + "/" + start,
            description:
              part.group.label +
              (part.starts.length > 1
                ? " · Page " + (offset + 1) + " of " + part.starts.length
                : ""),
            open: () => {
              if (current.id !== part.group.id) part.group.open(start);
              else if (start !== starts[active]) deck.selectStart(start);
            },
          };
        }
        offset -= part.starts.length;
      }
      throw new RangeError("Page indicator outside the collection history");
    },
  };
}
