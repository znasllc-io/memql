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
  conversation?: {
    proposalId: string;
    threadId: string;
    submission?: string;
    id: string;
    previous: Scene;
    confirmed: boolean;
    eligible?: boolean;
    status?: "canceled" | "reserved" | "superseded" | "unavailable";
    cancelFailed?: boolean;
    checkError?: string;
    reply: string;
    start: number;
  };
}

interface LayoutGroup {
  shape: string;
  original: Scene;
  selected: string;
  start: number;
  revisions: VisualRevision[];
}

function nextLayoutLabel(group: LayoutGroup) {
  return "Layout " + (group.revisions.filter(r => !r.conversation || r.conversation.confirmed).length + 2);
}

function restoreRetry(revision: VisualRevision) {
  const exchange = revision.conversation!;
  exchange.confirmed = true;
  exchange.status = undefined;
  revision.progress = {id:revision.id, state:"error", message:"The earlier layout attempt didn’t finish."};
  revision.recovery = {kind:"newAttempt"};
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
    const matching = group.revisions.find(r => (!r.conversation || r.conversation.confirmed) && !r.progress && key === sceneKey(r.scene));
    if (matching) {
      group.selected = matching.id;
      return;
    }
    // The default may have changed on another device. Keep the previous
    // baseline and all existing revision addresses available in this work.
    const previous = sceneKey(group.original);
    if (!group.revisions.some(r => (!r.conversation || r.conversation.confirmed) && !r.progress && previous === sceneKey(r.scene))) {
      const requestId = crypto.randomUUID();
      group.revisions.unshift({
        id: owner + "/layout-" + requestId, requestId, label: "Earlier layout",
        scene: group.original, start: group.start, note: "",
      });
    }
    group.original = scene;
    group.selected = owner;
  }
  restore(owner: string, shape: string, current: Scene, stops: {
    id: string; previous: Scene; result?: Scene; instruction?: string; eligible?: boolean; reply?: string;
    segmentId?: string; threadId?: string;
    canceled?: boolean; confirmed?: boolean; retryable?: boolean; superseded?: boolean;
  }[]) {
    if (!stops.length) return false;
    this.remember(owner, shape, current, 0);
    const group = this.groups.get(owner)!;
    if (group.shape !== shape) return false;
    const scenes = new Set([sceneKey(group.original), ...group.revisions.map(r => sceneKey(r.scene))]);
    let changed = false;
    for (const stop of stops) {
      const id = owner + "/layout-" + stop.id;
      // An eligible preview has no model answer until its layout is generated.
      const reply = stop.eligible && !stop.result ? "" : stop.reply ?? "";
      const known = group.revisions.find(r => r.id === id);
      if (known) {
        if (!known.conversation || stop.instruction !== known.note) continue;
        if (stop.segmentId && stop.threadId) {
          const segment = owner + "/conversation-" + stop.segmentId;
          if (known.conversation.id !== segment || known.conversation.threadId !== stop.threadId) {
            if (group.selected === known.conversation.id) group.selected = segment;
            known.conversation.id = segment;
            known.conversation.threadId = stop.threadId;
            changed = true;
          }
        }
        if (typeof stop.eligible === "boolean" && (stop.result || !known.conversation.confirmed) &&
            (known.conversation.reply !== reply || known.conversation.eligible !== stop.eligible)) {
          known.conversation.reply = reply;
          known.conversation.eligible = stop.eligible;
          changed = true;
        }
        const closed = stop.canceled ? "canceled" : stop.superseded ? "superseded" : undefined;
        if (closed && !stop.result && (known.conversation.status !== closed || known.conversation.confirmed)) {
          known.conversation.status = closed;
          known.conversation.confirmed = false;
          known.progress = undefined;
          known.recovery = undefined;
          if (group.selected === known.id) group.selected = known.conversation.id;
          changed = true;
        } else if (stop.retryable && !stop.result && !known.conversation.confirmed && known.conversation.status !== "canceled") {
          restoreRetry(known);
          changed = true;
        } else if (stop.confirmed && !stop.result && !known.conversation.confirmed
            && known.conversation.status !== "reserved" && known.conversation.status !== "canceled") {
          known.conversation.status = "reserved";
          changed = true;
        } else if (stop.result && (!known.conversation.confirmed || known.progress?.state === "error")) {
          known.conversation.confirmed = true;
          known.conversation.status = undefined;
          known.scene = stop.result;
          known.progress = undefined;
          known.recovery = undefined;
          changed = true;
        }
        continue;
      }
      if (!stop.result && !stop.instruction) continue;
      // If another layout became the default, retain the original source so
      // the stored exchange and its result remain in context.
      const previous = sceneKey(stop.previous);
      if (!scenes.has(previous)) {
        group.revisions.push({ id: id + "-source", requestId: stop.id, label: "Earlier layout", scene: stop.previous, start: 0, note: "" });
        scenes.add(previous);
      }
      const revision: VisualRevision = {
        id, requestId: stop.id, label: nextLayoutLabel(group),
        scene: stop.result ?? stop.previous, start: 0, note: stop.instruction ?? "",
        conversation: stop.instruction ? {
          id: owner + "/conversation-" + (stop.segmentId ?? stop.id), threadId:stop.threadId ?? stop.id,
          proposalId:stop.id, previous: stop.previous,
          status: stop.result ? undefined : stop.canceled ? "canceled" : stop.confirmed ? "reserved" : stop.superseded ? "superseded" : undefined,
          eligible: stop.eligible, reply, confirmed: !!stop.result, start: 0,
        } : undefined,
      };
      if (stop.retryable && !stop.result && !stop.canceled && revision.conversation) restoreRetry(revision);
      group.revisions.push(revision);
      if (stop.result) scenes.add(sceneKey(stop.result));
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
  conversation(owner: string) {
    const group = this.groups.get(owner);
    if (!group) return;
    for (let i = group.revisions.length - 1; i >= 0; i--) {
      const revision = group.revisions[i]!;
      if (revision.conversation?.id === group.selected) return revision;
    }
  }
  scene(owner: string, current: Scene | null) {
    return (
      this.conversation(owner)?.conversation?.previous ?? this.selected(owner)?.scene ?? this.groups.get(owner)?.original ?? current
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
    const open = this.conversation(owner)?.conversation;
    if (last) last.start = start;
    else if (!open) group.start = start;
    const requestId = crypto.randomUUID();
    const id = owner + "/layout-" + requestId;
    const source = open ?? last?.conversation;
    const thread = source ? group.revisions.filter(r => r.conversation?.threadId === source.threadId) : [];
    const tail = thread.at(-1)?.conversation;
    // Returning to an old result cannot change a newer branch. Only the
    // current end of the same thread can extend its proposal or result.
    const append = open && tail === open && !open.confirmed && !open.status && open.eligible !== undefined;
    const continues = last?.conversation && tail === last.conversation && tail.confirmed && !last.progress;
    const link = append ? {follows:open.proposalId} : continues ? {continues:last.conversation!.proposalId} : undefined;
    const revision: VisualRevision = {
      requestId,
      id,
      label: nextLayoutLabel(group),
      scene, note, start: 0,
      conversation: { id: append ? open.id : owner + "/conversation-" + requestId, previous: scene,
        threadId: link ? source!.threadId : requestId, proposalId:requestId,
        submission: append ? requestId : undefined,
        reply: "", confirmed: false, start: append ? open.start : 0 },
    };
    group.revisions.push(revision);
    const conversation = revision.conversation!;
    const from = group.selected;
    this.recordTurn(from, conversation.id, true, searchSerial);
    group.selected = conversation.id;
    return {revision, link, from};
  }
  discard(owner: string, revision: VisualRevision, from: string) {
    const group = this.groups.get(owner);
    if (!group) return false;
    const active = group.selected === revision.conversation?.id;
    group.revisions = group.revisions.filter(r => r !== revision);
    if (active && !this.conversation(owner)) group.selected = from;
    return active;
  }
  confirm(owner: string, revision: VisualRevision, searchSerial: number) {
    const group = this.groups.get(owner);
    const conversation = revision.conversation;
    if (!group || !conversation || this.conversation(owner) !== revision || conversation.confirmed || conversation.status || conversation.eligible !== true) return false;
    revision.label = nextLayoutLabel(group);
    conversation.cancelFailed = false;
    conversation.confirmed = true;
    group.selected = revision.id;
    this.recordTurn(conversation.id, revision.id, true, searchSerial);
    return true;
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
    controls: ChoiceDeck["controls"],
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
    const exchange = this.conversation(owner);
    const currentId = exchange?.conversation?.id ?? current?.id ?? owner;
    const origin = this.groups.get(owner);
    if (current && !current.progress) current.start = deck.start;
    else if (!current && !exchange && origin) origin.start = deck.start;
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
        const exchange = this.conversation(entry.id)?.conversation;
        if (exchange) {
          // Conversation pages index wrapped messages, independently of the
          // source collection's row offset.
          exchange.start = start;
          if (entry.id !== owner) entry.open(group!.start);
        } else if (entry.id !== owner) entry.open(start);
        else if (deck.start !== start) deck.selectStart(start);
        repaint();
      };
      const stops: ChoiceDeckTrail["groups"] = [{
        ...entry, start: group?.start ?? entry.start,
        open: (start?: number) => open(entry.id, start ?? group?.start ?? entry.start),
      }];
      const seen = new Set<string>();
      const addStop = (id: string, label: string, start: number) => stops.push({
        id, label, start, after: entry.after ? {group:stops.at(-1)!.id} : undefined,
        open: (requested = start) => open(id, requested),
      });
      for (const revision of group?.revisions ?? []) {
        const conversation = revision.conversation;
        if (conversation && !seen.has(conversation.id)) {
          seen.add(conversation.id);
          addStop(conversation.id, "Layout request", conversation.start);
        }
        if (!conversation || conversation.confirmed) addStop(revision.id, revision.label, revision.start);
      }
      return stops;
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
        !!this.selected(outerTurn.from) || !!this.selected(outerTurn.to) ||
        !!this.conversation(outerTurn.from) || !!this.conversation(outerTurn.to),
    };
    const turn = own
      ? { ...own, serial: own.serial + (outerTurn?.serial ?? 0) }
      : searchTurn;
    const progress = current?.progress;
    let transcript: ChoiceDeck["conversation"];
    if (exchange?.conversation && origin) {
      const segment = exchange.conversation;
      const entries = origin.revisions.filter(r => r.conversation?.threadId === segment.threadId);
      const segments = [...new Set(entries.map(r => r.conversation!.id))];
      const index = segments.indexOf(segment.id);
      const jump = (id?: string) => id ? () => {
        if (origin.selected === segment.id) groups.find(g => g.id === id)?.open();
      } : undefined;
      const turns = entries.filter(r => r.conversation!.id === segment.id);
      transcript = {request:exchange.note, reply:segment.reply,
        ...(turns.length > 1 || segments.length > 1 ? {
          submission:segment.submission,
          messages: turns.flatMap(r => [
            {speaker:"You" as const,text:r.note},
            ...(r.conversation!.reply ? [{speaker:"Meli" as const,text:r.conversation!.reply}] : []),
          ]),
          previous:jump(segments[index - 1]), next:jump(segments[index + 1]),
        } : {}),
      };
    }
    return {
      ...deck,
      ...(current?.conversation?.confirmed && !progress && current.conversation.reply && !deck.notice
        ? { notice: current.conversation.reply } : {}),
      ...(exchange?.conversation ? {
        sourceKey: exchange.conversation.id, start: exchange.conversation.start,
        selectStart: (start: number) => { exchange.conversation!.start = start; repaint(); },
        conversation: transcript,
        sections: undefined, choices: { layout: "stack" as const, items: [] }, controls,
        onPages: undefined,
        notice: exchange.conversation.status === "canceled" ? "Canceled"
          : exchange.conversation.status === "reserved" ? "Generation requested"
          : exchange.conversation.status === "unavailable" ? "This request is no longer available."
          : !exchange.conversation.confirmed && exchange.conversation.cancelFailed ? "Couldn’t cancel. Try again."
          : exchange.conversation.eligible === undefined ? exchange.conversation.checkError ?? "Checking layout request…"
          : undefined,
      } : {}),
      ...(progress
        ? {
            sections: undefined,
            choices: { layout: "stack", items: [] },
            start: 0,
            controls,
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
