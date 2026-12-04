import type { ChoiceDeck, ChoiceDeckTrail } from "./choiceDeck";
import { sceneKey, type Scene } from "./scene";
import type { LayoutRecovery } from "./generationRecovery";

export interface VisualRevision {
  requestId: string;
  id: string;
  label: string;
  scene: Scene;
  start: number;
  progress?: ChoiceDeck["progress"];
  note: string;
  recovery?: LayoutRecovery;
}

interface LayoutGroup {
  shape: string;
  original: Scene;
  selected: string;
  start: number;
  revisions: VisualRevision[];
}

// History holds descriptors and offsets. Each stop draws current, authorized data.
export class VisualHistory {
  private readonly groups = new Map<string, LayoutGroup>();
  private serial = 0;
  private searchSerial = 0;
  private turn?: ChoiceDeckTrail["transition"];

  checkShape(owner: string, shape: string) {
    const group = this.groups.get(owner);
    if (!group || group.shape === shape) return false;
    this.groups.delete(owner);
    this.turn = undefined;
    return true;
  }
  remember(owner: string, shape: string, scene: Scene, start: number) {
    if (!this.groups.has(owner))
      this.groups.set(owner, {
        shape,
        original: scene,
        selected: owner,
        start,
        revisions: [],
      });
  }
  openDefault(owner: string, shape: string, scene: Scene) {
    const group = this.groups.get(owner);
    if (!group || group.shape !== shape) return;
    this.turn = undefined;
    const key = sceneKey(scene);
    if (key === sceneKey(group.original)) {
      group.selected = owner;
      return;
    }
    const matching = group.revisions.find(r => !r.progress && key === sceneKey(r.scene));
    if (matching) {
      group.selected = matching.id;
      return;
    }
    // The default may have changed on another device. Keep the previous
    // baseline and all existing revision addresses available in this work.
    const previous = sceneKey(group.original);
    if (!group.revisions.some(r => !r.progress && previous === sceneKey(r.scene))) {
      const requestId = crypto.randomUUID();
      group.revisions.unshift({
        id: owner + "/layout-" + requestId, requestId, label: "Earlier layout",
        scene: group.original, start: group.start, note: "",
      });
    }
    group.original = scene;
    group.selected = owner;
  }
  restore(owner: string, shape: string, current: Scene, stops: { id: string; previous: Scene; result: Scene }[]) {
    if (!stops.length) return false;
    this.remember(owner, shape, current, 0);
    const group = this.groups.get(owner)!;
    if (group.shape !== shape) return false;
    const known = new Set(group.revisions.map(r => r.id));
    const scenes = new Set([sceneKey(group.original), ...group.revisions.map(r => sceneKey(r.scene))]);
    let changed = false;
    for (const stop of stops) {
      const id = owner + "/layout-" + stop.id;
      if (known.has(id)) continue;
      // A subsequently chosen default can differ from the layout that was on
      // screen during generation. Keep both available for historical review.
      const previous = sceneKey(stop.previous);
      if (!scenes.has(previous)) {
        group.revisions.push({ id: id + "-source", requestId: stop.id, label: "Earlier layout", scene: stop.previous, start: 0, note: "" });
        scenes.add(previous);
      }
      group.revisions.push({ id, requestId: stop.id, label: "Layout " + (group.revisions.length + 2), scene: stop.result, start: 0, note: "" });
      scenes.add(sceneKey(stop.result));
      known.add(id);
      changed = true;
    }
    return changed;
  }
  hasRevisions(owner: string) {
    return !!this.groups.get(owner)?.revisions.length;
  }
  selected(owner: string) {
    const group = this.groups.get(owner);
    return group?.revisions.find((r) => r.id === group.selected);
  }
  scene(owner: string, current: Scene | null) {
    return (
      this.selected(owner)?.scene ?? this.groups.get(owner)?.original ?? current
    );
  }
  add(
    owner: string,
    shape: string,
    scene: Scene,
    start: number,
    note: string,
    searchSerial: number,
  ) {
    const group: LayoutGroup = this.groups.get(owner) ?? {
      shape,
      original: scene,
      selected: owner,
      start,
      revisions: [],
    };
    this.groups.set(owner, group);
    const last = this.selected(owner);
    if (last) last.start = start;
    else group.start = start;
    const requestId = crypto.randomUUID();
    const id = owner + "/layout-" + requestId;
    const revision: VisualRevision = {
      requestId,
      id,
      label:
        "Layout " +
        (group.revisions.length + 2) +
        (note.trim() ? " · " + note.trim() : ""),
      scene,
      note,
      start: 0,
      progress: { id, state: "loading", message: "Preparing your layout…" },
    };
    group.revisions.push(revision);
    this.recordTurn(group.selected, id, true, searchSerial);
    group.selected = id;
    return revision;
  }
  private recordTurn(
    from: string,
    to: string,
    forward: boolean,
    searchSerial: number,
  ) {
    if (from === to) return;
    this.searchSerial = searchSerial;
    this.turn = {
      from,
      to,
      direction: forward ? "forward" : "backward",
      serial: ++this.serial,
      allowLayoutChange: true,
    };
  }
  // Insert revisions next to their originating search in the same dot rail.
  deck(
    deck: ChoiceDeck,
    owner: string,
    authority: string,
    repaint: () => void,
    recovery: ChoiceDeck["controls"],
  ): ChoiceDeck {
    const parent = deck.trail;
    const base: ChoiceDeckTrail["groups"] = parent?.groups ?? [
      {
        id: owner,
        label: deck.noun,
        start: deck.start,
        open: (start = deck.start) => deck.selectStart(start),
      },
    ];
    const current = this.selected(owner);
    const currentId = current?.id ?? owner;
    const origin = this.groups.get(owner);
    if (current && !current.progress) current.start = deck.start;
    else if (!current && origin) origin.start = deck.start;
    const groups: ChoiceDeckTrail["groups"] = base.flatMap((entry) => {
      const group = this.groups.get(entry.id);
      const open = (id: string, start: number) => {
        if (id === currentId) return;
        if (group) group.selected = id;
        const index = groups.findIndex((g) => g.id === id);
        this.recordTurn(
          currentId,
          id,
          index > groups.findIndex((g) => g.id === currentId),
          parent?.transition?.serial ?? 0,
        );
        if (entry.id !== owner) entry.open(start);
        else if (deck.start !== start) deck.selectStart(start);
        repaint();
      };
      return [
        {
          ...entry,
          start: group?.start ?? entry.start,
          open: (start?: number) =>
            open(entry.id, start ?? group?.start ?? entry.start),
        },
        ...(group?.revisions ?? []).map((r, index) => ({
          id: r.id,
          after: entry.after ? { group: group!.revisions[index - 1]?.id ?? entry.id } : undefined,
          label: r.label,
          start: r.start,
          open: (start?: number) => open(r.id, start ?? r.start),
        })),
      ];
    });
    const own =
      this.turn?.to === currentId &&
      this.searchSerial === (parent?.transition?.serial ?? 0)
        ? this.turn
        : undefined;
    // The route owns ordinary search turns; a search can depart from a revision.
    const outerTurn = parent?.transition;
    const searchTurn: ChoiceDeckTrail["transition"] = outerTurn && {
      ...outerTurn,
      from: this.groups.get(outerTurn.from)?.selected ?? outerTurn.from,
      to: this.groups.get(outerTurn.to)?.selected ?? outerTurn.to,
      serial: this.serial + outerTurn.serial,
      allowLayoutChange: outerTurn.allowLayoutChange ||
        !!this.selected(outerTurn.from) || !!this.selected(outerTurn.to),
    };
    const turn = own
      ? { ...own, serial: own.serial + (outerTurn?.serial ?? 0) }
      : searchTurn;
    const progress = current?.progress;
    return {
      ...deck,
      ...(progress
        ? {
            sections: undefined,
            choices: { layout: "stack", items: [] },
            start: 0,
            controls: recovery,
            onPages: undefined,
            notice: undefined,
            progress,
          }
        : {}),
      trail: {
        groups,
        active: groups.findIndex((g) => g.id === currentId),
        authorityKey: parent?.authorityKey ?? authority,
        revisionHistoryKey: authority,
        transition: turn,
      },
    };
  }
}
