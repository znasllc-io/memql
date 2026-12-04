import type { CanvasPosition, Place } from "./navigation";

export interface RailStops {
  active: number;
  count: number;
  at: (index: number) => {
    key: string;
    description?: string;
    conversation?: string;
    open: () => void;
  };
}

export function singleStop(label: string): RailStops {
  return {
    active: 0,
    count: 1,
    at: () => ({ key: "view", description: label, open: () => {} }),
  };
}

// Scan only conversation stops in the same receipt. open() uses the existing
// browser-history entry and restores its exact local group.
export function conversationNeighbors(rail: RailStops) {
  const links: { previous?: () => void; next?: () => void } = {};
  if (!rail.count) return links;
  const thread = rail.at(rail.active).conversation;
  if (!thread) return links;
  for (const direction of [-1, 1]) {
    for (let i = rail.active + direction; i >= 0 && i < rail.count; i += direction) {
      const stop = rail.at(i);
      if (stop.conversation === thread) {
        links[direction < 0 ? "previous" : "next"] = stop.open;
        break;
      }
    }
  }
  return links;
}

type Stop = { key: string; description?: string; conversation?: string };
type Address = Extract<
  Place,
  { type: "apps" | "settings" | "context" | "operation" }
>;

function addressOf(place: Place): Address | undefined {
  const receiptId = place.receiptId;
  switch (place.type) {
    case "apps":
    case "settings":
      // A directory search trail contains only committed filters, page starts
      // and local group addresses. Unsaved form values live on CanvasPosition.
      return {
        type: place.type,
        receiptId,
        goalId: place.goalId,
        search: place.search,
        finding: place.finding,
        page: place.page,
        start: place.start,
        limit: place.limit,
        origin: place.origin,
        searches: place.searches && structuredClone(place.searches),
      };
    case "context":
      return {
        type: place.type,
        receiptId,
        app: place.app,
        topic: place.topic,
        page: place.page,
        search: place.search,
        finding: place.finding,
      };
    case "operation":
      return { type: place.type, receiptId, app: place.app, tool: place.tool };
    default:
      // Other routes can carry record bodies or enter work creation/review.
      return undefined;
  }
}

const isHive = (type?: Place["type"]) => type === "time" || type === "calendar";
const isDirectory = (type?: Place["type"]) => type === "settings" || type === "apps";
function dailyKey(place: Place) {
  return (place.type === "settings" || place.type === "apps") && place.goalId
    ? JSON.stringify([place.type, place.goalId]) : undefined;
}
interface Visit {
  id: number;
  snapshotVersion?: number;
  kind?: Place["type"];
  daily?: string;
  saved?: { place: Place; position: CanvasPosition };
  parent?: Visit;
  origin?: {
    key: string;
    index: number;
    resultOffset?: number;
    receipt?: CanvasPosition["receipt"];
  };
  address?: Address;
  addressKey?: string;
  stops: Stop[];
  order: number;
}
export interface TurnSheet {
  image: HTMLCanvasElement;
  box: { x: number; y: number; w: number; h: number };
  night: boolean;
  cursor?: number;
}
export interface JourneyTurn {
  serial: number;
  direction: 1 | -1;
  at: number;
  take: () => TurnSheet | undefined;
}
export interface ViewRail {
  showStops: boolean;
  turn?: JourneyTurn;
  capture: (read: () => TurnSheet | undefined) => void;
  focusOnArrival: (key: string) => void;
  takeFocus: (key: string) => boolean;
  bind: (local: RailStops, label: string) => RailStops;
}

interface Range {
  visit: Visit;
  from: number;
  to: number;
}

// Browser history owns route data and scroll positions. The rail links visits to
// the exact local stop that opened them. A displaced directory or operation can
// reopen from its address and resolve the current authorized catalog again.
export class JourneyRail {
  private visits = new Map<number, Visit>();
  private daily = new Map<string, Visit>();
  private directoryRoots = new Map<string, Visit>();
  private byPosition = new WeakMap<CanvasPosition, Visit>();
  private mounted?: { visit: Visit; local: RailStops; label: string };
  private capture?: () => TurnSheet | undefined;
  private focusKey?: string;
  private pending?: { visit: Visit; key: string; direction: 1 | -1 };
  private serial = 0;
  private visitSequence = 0;
  private order = 0;
  turn?: JourneyTurn;

  private create(position: CanvasPosition) {
    const visit: Visit = {
      id: ++this.visitSequence,
      stops: [],
      order: ++this.order,
    };
    this.visits.set(visit.id, visit);
    this.byPosition.set(position, visit);
    return visit;
  }

  private visit(position: CanvasPosition) {
    return this.byPosition.get(position) ?? this.create(position);
  }

  viewKey(position: CanvasPosition) {
    const visit = this.visit(position);
    return [visit.kind, visit.id, visit.snapshotVersion ?? 0].join("/");
  }

  savedPlace(position: CanvasPosition) {
    return this.byPosition.get(position)?.saved?.place;
  }

  private remember(visit: Visit, place: Place, position: CanvasPosition) {
    visit.kind = place.type;
    const rootKey = dailyKey(place);
    if (rootKey) this.directoryRoots.set(rootKey, visit);
    visit.daily = rootKey ??
      (["context", "operation", "result", "collection"].includes(place.type) ? visit.parent?.daily : undefined);
    visit.saved = visit.daily ? { place, position } : undefined;
  }

  ancestors(
    position: CanvasPosition,
    positions: CanvasPosition[],
  ): CanvasPosition[] {
    const available = new Map(positions.map((p) => [this.visit(p), p]));
    const parents: CanvasPosition[] = [];
    for (let visit = this.visit(position).parent; visit; visit = visit.parent) {
      const existing = available.get(visit) ?? visit.saved?.position;
      if (existing) parents.push(existing);
    }
    return parents;
  }

  // Return the route already occupying this address when the same action is
  // opened again. A different search, revision or page is a different origin.
  push(
    prior: CanvasPosition,
    next: CanvasPosition,
    place: Place,
    restored?: number,
    refreshDirectory = false,
  ) {
    const parent = this.visit(prior);
    const active =
      this.mounted?.visit === parent ? this.mounted.local : undefined;
    const origin = {
      key: active?.count ? active.at(active.active).key : "view",
      index: active?.active ?? 0,
      resultOffset: prior.resultOffset,
      receipt: prior.receipt && { ...prior.receipt },
    };
    const address = addressOf(place);
    const addressKey = address && JSON.stringify(address);
    const key = dailyKey(place);
    let visit = restored !== undefined ? this.visits.get(restored) : key
      ? (refreshDirectory ? this.directoryRoots : this.daily).get(key) : undefined;
    if (!visit && addressKey) {
      visit = [...this.visits.values()].find(
        (entry) =>
          entry.parent === parent &&
          entry.origin?.key === origin.key &&
          entry.addressKey === addressKey,
      );
    }
    if (visit) {
      if (visit.saved) {
        next = visit.saved.position;
        if (refreshDirectory && key) {
          // Another device changed the directory. Fitted offsets, revision
          // groups and descendant anchors belong to the previous snapshot.
          delete next.visuals;
          delete next.deckRail;
          delete next.resultOffset;
          visit.stops = [];
          visit.snapshotVersion = (visit.snapshotVersion ?? 0) + 1;
          for (const child of this.visits.values()) {
            if (child.parent === visit) child.parent = undefined;
            if (child !== visit && child.daily === key) {
              child.daily = undefined;
              child.saved = undefined;
            }
          }
        } else place = { ...visit.saved.place };
      }
      this.byPosition.set(next, visit);
      if (restored === undefined && !key) {
        visit.order = ++this.order;
        visit.origin = origin;
        visit.address = address;
      }
    } else {
      visit = this.create(next);
      visit.parent = parent;
      visit.origin = origin;
      visit.address = address;
      visit.addressKey = addressKey;
    }
    // Reopening the daily work requests its current default. Following a rail
    // stop or browser history instead preserves the explicitly viewed layout.
    if (key && restored === undefined) next.visualDefaultOpen = { pending: true };
    this.remember(visit, place, next);
    this.leave(prior, next, 1);
    return { place, position: next };
  }

  replace(prior: CanvasPosition, next: CanvasPosition, place: Place) {
    const visit = this.visit(prior);
    this.remember(visit, place, next);
    if (visit.daily && !this.daily.has(visit.daily)) this.daily.set(visit.daily, visit);
    visit.address = addressOf(place);
    if (prior === next) return;
    visit.addressKey = visit.address && JSON.stringify(visit.address);
    this.byPosition.set(next, visit);
    visit.stops = [];
    if (this.mounted?.visit === visit) {
      this.mounted = undefined;
      this.capture = undefined;
    }
  }

  // A displaced result can contain actual records and has no restorable address.
  // Drop these visits with the discarded browser branch.
  prune(positions: CanvasPosition[]) {
    const live = new Set(positions.map((position) => this.visit(position)));
    for (const visit of this.visits.values()) {
      if (live.has(visit) || visit.saved) continue;
      if (!visit.address || !visit.parent || !this.visits.has(visit.parent.id))
        this.visits.delete(visit.id);
    }
    for (const visit of live)
      if (visit.parent && !this.visits.has(visit.parent.id))
        visit.parent = undefined;
  }

  leave(prior: CanvasPosition, next: CanvasPosition, direction: 1 | -1) {
    const from = this.visit(prior);
    const to = this.visit(next);
    if (to.daily) this.daily.set(to.daily, to);
    if (this.mounted?.visit === from) {
      const { local, label } = this.mounted;
      from.stops = Array.from({ length: local.count }, (_, i) => {
        const { key, description, conversation } = local.at(i);
        return { key, description: description || label, conversation };
      });
    }
    if (
      from.parent === to &&
      from.origin &&
      (this.pending?.visit !== to || this.pending.key === from.origin.key)
    ) {
      next.resultOffset = from.origin.resultOffset;
      next.receipt = from.origin.receipt && { ...from.origin.receipt };
    }
    if (this.pending?.visit === to) direction = this.pending.direction;
    else
      this.pending =
        from.parent === to && from.origin
          ? { visit: to, key: from.origin.key, direction }
          : undefined;
    let sheet = this.capture?.();
    this.capture = undefined;
    this.mounted = undefined;
    if (sheet)
      setTimeout(() => {
        sheet = undefined;
      }, 550);
    this.turn = {
      serial: ++this.serial,
      direction,
      at: performance.now(),
      take: () => {
        const source = sheet;
        sheet = undefined;
        return source;
      },
    };
  }

  forVisit(
    positions: CanvasPosition[],
    step: number,
    go: (step: number) => void,
    restore: (place: Place, visit: number) => void,
  ): ViewRail {
    const current = this.visit(positions[step]!);
    const showStops = !isHive(current.kind);
    return {
      showStops,
      turn: this.turn,
      capture: (read) => {
        this.capture = read;
      },
      focusOnArrival: (key) => {
        this.focusKey = key;
      },
      takeFocus: (key) => {
        if (this.focusKey !== key) return false;
        this.focusKey = undefined;
        return true;
      },
      bind: (local, label) => {
        if (!showStops) return { active: 0, count: 0, at: () => { throw new RangeError("Hive has no page rail"); } };
        this.mounted = { visit: current, local, label };
        if (this.pending?.visit === current) {
          for (let i = 0; i < local.count; i++) {
            const stop = local.at(i);
            if (stop.key !== this.pending.key) continue;
            this.pending = undefined;
            if (i !== local.active) stop.open();
            break;
          }
        }
        const stepOf = new Map(
          positions.map((position, index) => [this.visit(position), index]),
        );
        const stopAt = (visit: Visit, i: number): Stop | undefined =>
          visit === current ? local.at(i) : visit.stops[i];
        const ranges: Range[] = [];
        const children = new Map<Visit | undefined, Visit[]>();
        for (const visit of this.visits.values()) {
          if (isHive(visit.kind) || isDirectory(visit.kind)) continue;
          const siblings = children.get(visit.parent) ?? [];
          siblings.push(visit);
          children.set(visit.parent, siblings);
        }
        function append(visit: Visit) {
          const length =
            visit === current ? local.count : visit.stops.length || 1;
          const edges = (children.get(visit) ?? [])
            .map((child) => {
              const origin = child.origin!;
              let page = Math.min(origin.index, length - 1);
              if (stopAt(visit, page)?.key !== origin.key) {
                for (let i = 0; i < length; i++)
                  if (stopAt(visit, i)?.key === origin.key) {
                    page = i;
                    break;
                  }
              }
              return { child, page };
            })
            .sort((a, b) => a.page - b.page || b.child.order - a.child.order);
          let from = 0;
          for (const { child, page } of edges) {
            if (page >= from) ranges.push({ visit, from, to: page + 1 });
            append(child);
            from = page + 1;
          }
          if (from < length) ranges.push({ visit, from, to: length });
        }
        let root = current;
        while (!isDirectory(root.kind) && root.parent && !isHive(root.parent.kind)) root = root.parent;
        append(root);

        let active = 0,
          count = 0;
        for (const range of ranges) {
          if (
            range.visit === current &&
            range.from <= local.active &&
            local.active < range.to
          )
            active = count + local.active - range.from;
          count += range.to - range.from;
        }
        return {
          active,
          count,
          at: (index) => {
            let offset = index;
            for (const range of ranges) {
              const length = range.to - range.from;
              if (offset >= length) {
                offset -= length;
                continue;
              }
              const ordinal = range.from + offset,
                target = range.visit;
              const stop = stopAt(target, ordinal);
              const key = stop?.key ?? "view";
              return {
                key: target.id + "/" + key,
                conversation: stop?.conversation,
                description:
                  stop?.description || (target === current ? label : undefined),
                open: () => {
                  if (target === current) {
                    this.pending = undefined;
                    local.at(ordinal).open();
                    return;
                  }
                  this.pending = {
                    visit: target,
                    key,
                    direction: index > active ? 1 : -1,
                  };
                  const dest = stepOf.get(target);
                  if (dest !== undefined) go(dest);
                  else if (target.saved) restore({ ...target.saved.place }, target.id);
                  else if (target.address)
                    restore(structuredClone(target.address), target.id);
                },
              };
            }
            throw new RangeError("Journey stop outside the rail");
          },
        };
      },
    };
  }
}
