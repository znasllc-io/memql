import type { ChoiceDeck, ChoiceDeckTrail } from "./choiceDeck";
import { conversationMessages } from "./conversationLayout";
import { sceneKey, title, type Scene } from "./scene";
import type { LayoutRecovery } from "./generationRecovery";

export interface VisualRevision {
  requestId: string;
  id: string;
  previous: Scene;
  scene: Scene;
  progress?: ChoiceDeck["progress"];
  note: string;
  recovery?: LayoutRecovery;
  conversation?: {
    proposalId: string;
    threadId: string;
    submission?: string;
    id: string;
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
  defaults: Scene[];
  displayed: Scene;
  selected: string;
  start: number;
  revisions: VisualRevision[];
}

interface DiscardReview {
  owner: string;
  readonly id: string;
  submission: string;
  changes: readonly string[];
  exchange?: VisualRevision;
}

function layoutDescription(scene: Scene) {
  const names = { records:"List", segmented:"Segmented choices", summary:scene.kind === "collection" ? "Grid" : "Summary",
    metrics:"Metrics", relations:"Related records", diagram:"Diagram", status:"Status" };
  const parts = [...new Set(scene.parts?.map(part => names[part.type]))];
  const name = parts[0] || "Saved layout";
  const details = [...parts.slice(1), scene.layout?.sectionGap === "wide" && "Wider section spacing",
    scene.layout?.rowDensity === "compact" && "Compact rows", scene.layout?.rowDividers === "line" && "Row dividers",
    scene.layout?.selectionIndicator === "highlight" && !parts.includes("Segmented choices") && "Highlight only",
    scene.layout?.selectionIndicator === "check" && "Check on selected choice",
    scene.layout?.choiceIcons === "show" && "Icons with labels",
    scene.layout?.choiceIcons === "only" && "Icons with selected label below",
    scene.layout?.choiceIcons === "hide" && parts.includes("Segmented choices") && "Text labels",
    scene.layout?.groupBy && "Grouped by " + title(scene.layout.groupBy), scene.layout?.pageSize && scene.layout.pageSize + " per page",
  ].filter(Boolean);
  return {title:name, detail:details.join(" · "), summary:[name, ...details].join(" · ")};
}

function completed(revision: VisualRevision) {
  return !revision.progress && (!revision.conversation || revision.conversation.confirmed);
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
  private review?: DiscardReview;

  discardReview(owner: string) {
    return this.review?.owner === owner ? this.review : undefined;
  }
  beginDiscardReview(owner: string, changes: readonly string[], searchSerial: number) {
    const group = this.groups.get(owner);
    if (!changes.length || this.review || (group && group.selected !== owner)) return false;
    // A local confirmation can share the open transcript without becoming a
    // provider proposal or supplanting the proposal's own confirmation.
    const last = group?.revisions.at(-1);
    const exchange = last?.conversation && !last.conversation.confirmed && !last.conversation.status && !last.progress
      ? last : undefined;
    this.review = {
      owner, changes: [...changes], exchange, submission: crypto.randomUUID(),
      get id() { return exchange?.conversation?.id ?? owner + "/unsaved-changes"; },
    };
    this.recordTurn(owner, this.review.id, true, searchSerial);
    return true;
  }
  endDiscardReview(review: DiscardReview, searchSerial?: number) {
    if (this.review !== review) return false;
    this.review = undefined;
    if (searchSerial !== undefined) this.recordTurn(review.id, review.owner, false, searchSerial);
    return true;
  }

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
        defaults: [scene],
        displayed: scene,
        selected: owner,
        start,
        revisions: [],
      });
  }
  openDefault(owner: string, shape: string, scene: Scene) {
    const group = this.groups.get(owner);
    if (!group || group.shape !== shape) return;
    this.turn = undefined;
    if (!this.versions(owner).some(v => v.id === sceneKey(scene))) group.defaults.push(scene);
    group.displayed = scene;
    group.selected = owner;
  }

  // Reconstruct chronology from the stored starting and resulting descriptors.
  // A bookmarked opening layout can itself be a later revision of this session.
  versions(owner: string, saved: Scene[] = [], fallback?: Scene) {
    const group = this.groups.get(owner);
    const layouts = new Map<string, {id: string; scene: Scene; detail?: string}>();
    const remember = (scene: Scene, detail?: string) => {
      const id = sceneKey(scene);
      if (!layouts.has(id) || detail) layouts.set(id, {id, scene, detail});
    };
    if (group) {
      for (const revision of group.revisions) {
        remember(revision.previous);
        if (completed(revision)) remember(revision.scene, revision.conversation?.reply || revision.note || undefined);
      }
    }
    const initial = group?.defaults[0] ?? fallback;
    if (!layouts.size && initial) remember(initial);
    const displayed = group?.displayed ?? fallback;
    const current = displayed && sceneKey(displayed);
    const versions = [...layouts.values()].map((v, i) => ({...v, label: "Version " + (i + 1),
      detail: v.detail || layoutDescription(v.scene).summary, selected: v.id === current})).reverse();
    // Account history is ordered by the last save (including feedback), which
    // cannot establish a creation order for designs outside this session.
    for (const scene of [...saved, ...(group?.defaults ?? []), ...(displayed ? [displayed] : [])]) {
      const id = sceneKey(scene);
      if (layouts.has(id)) continue;
      layouts.set(id, {id, scene});
      const {title, detail} = layoutDescription(scene);
      versions.push({id, scene, label:title, detail, selected:id === current});
    }
    return versions;
  }
  selectVersion(owner: string, shape: string, id: string, saved?: Scene[]) {
    const group = this.groups.get(owner);
    if (!group || group.shape !== shape || group.selected !== owner) return false;
    const version = this.versions(owner, saved).find(v => v.id === id);
    if (!version || version.selected) return false;
    group.displayed = version.scene;
    return true;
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
          group.displayed = stop.result;
          known.progress = undefined;
          known.recovery = undefined;
          changed = true;
        }
        continue;
      }
      if (!stop.result && !stop.instruction) continue;
      const revision: VisualRevision = {
        id, requestId: stop.id, previous: stop.previous,
        scene: stop.result ?? stop.previous, note: stop.instruction ?? "",
        conversation: stop.instruction ? {
          id: owner + "/conversation-" + (stop.segmentId ?? stop.id), threadId:stop.threadId ?? stop.id,
          proposalId:stop.id,
          status: stop.result ? undefined : stop.canceled ? "canceled" : stop.confirmed ? "reserved" : stop.superseded ? "superseded" : undefined,
          eligible: stop.eligible, reply, confirmed: !!stop.result, start: 0,
        } : undefined,
      };
      if (stop.retryable && !stop.result && !stop.canceled && revision.conversation) restoreRetry(revision);
      group.revisions.push(revision);
      changed = true;
    }
    return changed;
  }
  hasRevisions(owner: string) {
    return !!this.groups.get(owner)?.revisions.length;
  }
  selected(owner: string) {
    const group = this.groups.get(owner);
    if (!group || group.selected !== owner) return;
    const key = sceneKey(group.displayed);
    for (let i = group.revisions.length - 1; i >= 0; i--) {
      const revision = group.revisions[i]!;
      if (completed(revision) && sceneKey(revision.scene) === key) return revision;
    }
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
    return this.conversation(owner)?.previous ?? this.groups.get(owner)?.displayed ?? current;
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
      defaults: [scene],
      displayed: scene,
      selected: owner,
      start,
      revisions: [],
    };
    this.groups.set(owner, group);
    const last = this.selected(owner);
    const open = this.conversation(owner)?.conversation;
    if (!open) group.start = start;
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
      previous: scene, scene, note,
      conversation: { id: append ? open.id : owner + "/conversation-" + requestId,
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
  confirm(owner: string, revision: VisualRevision) {
    const group = this.groups.get(owner);
    const conversation = revision.conversation;
    if (!group || !conversation || this.conversation(owner) !== revision || conversation.confirmed || conversation.status || conversation.eligible !== true) return false;
    conversation.cancelFailed = false;
    conversation.confirmed = true;
    return true;
  }
  complete(owner: string, revision: VisualRevision, scene: Scene, searchSerial?: number) {
    const group = this.groups.get(owner);
    if (!group || !group.revisions.includes(revision)) return;
    revision.scene = scene;
    revision.progress = undefined;
    group.displayed = scene;
    // Only the person still watching these bees turns back to the source.
    if (this.conversation(owner) === revision) {
      if (searchSerial !== undefined) this.recordTurn(group.selected, owner, false, searchSerial);
      group.selected = owner;
    }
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
  // Layout requests share their source rail. Versions render in its original slot.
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
    const review = this.discardReview(owner);
    const exchange = review ? review.exchange : this.conversation(owner);
    const currentId = review?.id ?? exchange?.conversation?.id ?? owner;
    const origin = this.groups.get(owner);
    if (!exchange && !review && origin) origin.start = deck.start;
    const groups: ChoiceDeckTrail["groups"] = base.flatMap((entry) => {
      const group = this.groups.get(entry.id);
      const open = (id: string, start: number) => {
        if (id === currentId || this.discardReview(owner) !== review) return;
        if (review) this.endDiscardReview(review);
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
      }
      if (review?.owner === entry.id && !seen.has(review.id))
        addStop(review.id, "Unsaved changes", 0);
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
    const progress = review ? undefined : exchange?.progress;
    let transcript: ChoiceDeck["conversation"];
    if (exchange?.conversation && origin) {
      const segment = exchange.conversation;
      const entries = origin.revisions.filter(r => r.conversation?.threadId === segment.threadId);
      const segments = [...new Set(entries.map(r => r.conversation!.id))];
      const index = segments.indexOf(segment.id);
      const jump = (id?: string) => id ? () => {
        if ((this.discardReview(owner)?.id ?? origin.selected) === segment.id) groups.find(g => g.id === id)?.open();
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
    if (review) {
      const text = "You have unsaved changes.\n\n" + review.changes.join("\n");
      transcript = {
        ...transcript, submission: review.submission, announcement: text,
        messages: [...(transcript ? conversationMessages(transcript) : []), {speaker: "Meli", text}],
      };
    }
    return {
      ...deck,
      ...(transcript ? {
        sourceKey: currentId, start: exchange?.conversation?.start ?? 0,
        selectStart: (start: number) => {
          if (exchange?.conversation) {
            exchange.conversation.start = start;
            repaint();
          }
        },
        conversation: transcript,
        description: undefined,
        sections: undefined, choices: { layout: "stack" as const, items: [] }, controls,
        onPages: undefined,
        notice: review || !exchange?.conversation ? undefined
          : exchange.conversation.status === "canceled" ? "Canceled"
          : exchange.conversation.status === "reserved" ? "Generation requested"
          : exchange.conversation.status === "unavailable" ? "This request is no longer available."
          : !exchange.conversation.confirmed && exchange.conversation.cancelFailed ? "Couldn’t cancel. Try again."
          : exchange.conversation.eligible === undefined ? exchange.conversation.checkError ?? "Checking layout request…"
          : undefined,
      } : {}),
      ...(progress
        ? {
            conversation: undefined,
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
