import type { ChoiceDeck, ChoiceDeckTrail } from "./choiceDeck";
import type { Scene } from "./scene";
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
    const id = owner + "/layout-" + ++this.serial;
    const revision: VisualRevision = {
      requestId: crypto.randomUUID(),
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
