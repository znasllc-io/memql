import { speakerLabelHeight } from "./conversationLayout";
import { paragraphLeading } from "./paragraphPages";
import type { Place } from "./navigation";
import type { Entry } from "./Canvas";
import type { Browse, BrowsePage } from "./collection";
import { record, rowLabel, summary, title, type Data } from "./scene";
export type ReceiptSection = (
  | { type: "batch"; browse: Browse; page: BrowsePage; fields: string[]; groupId?: number; scope?: string }
  | { type: "detail"; record: Data; fields: string[] }
) & { id: number; at: number; app: string; tool: string; label: string };
export class Receipt {
  conversationId?: string;
  lastPlace?: Extract<Place, { type: "collection" }>;
  interruptedAfter = new Set<string>();
  applied = new WeakSet<object>();
  sections: ReceiptSection[] = [];
  pages = new Map<string, BrowsePage>();
  next = 1;
  versions = new Map<string, Browse>();
  currentBatch = new Map<string, number>();
  add(
    section:
      | Omit<Extract<ReceiptSection, { type: "batch" }>, "id" | "at">
      | Omit<Extract<ReceiptSection, { type: "detail" }>, "id" | "at">,
  ) {
    const id = this.next++;
    this.sections = [...this.sections, { ...section, id, at: Date.now() }];
    return id;
  }
  prune(allowed: Set<string>) {
    const revoked = this.sections.some(
      (s) => !allowed.has(s.app + "/" + s.tool),
    );
    if (
      this.lastPlace &&
      !allowed.has(this.lastPlace.app + "/" + this.lastPlace.tool)
    )
      this.lastPlace = undefined;
    if (revoked) {
      this.sections = this.sections.filter((s) =>
        allowed.has(s.app + "/" + s.tool),
      );
      this.pages.clear();
      const retained = new Set(this.sections.map(section => section.id));
      for (const [scope, id] of this.currentBatch)
        if (!retained.has(id)) this.currentBatch.delete(scope);
      for (const k of this.versions.keys())
        if (!allowed.has(k)) this.versions.delete(k);
    }
  }
}
export interface ReceiptLayout {
  offsets: number[];
  controlRows: number[];
  height: number;
  anchors: Map<string, number>;
  groups: { key: string; label: string; y: number }[];
  lines: Map<number, string[]>;
}
export function receiptLayout(
  entries: Entry[],
  small: boolean,
  wrap?: (s: string, row: Entry) => string[],
  measureBlock?: (entry: Entry) => number | undefined,
  inlineHeights?: ReadonlyMap<string, number>,
): ReceiptLayout {
  let height = 0;
  const offsets: number[] = [],
    controlRows: number[] = [],
    anchors = new Map<string, number>(),
    groups: ReceiptLayout["groups"] = [],
    lines = new Map<number, string[]>();
  for (const [i, row] of entries.entries()) {
    offsets.push(height);
    if (row.controls) controlRows.push(i);
    if (row.scrollAnchor) anchors.set(row.scrollAnchor, height);
    if (row.anchor) {
      anchors.set(row.anchor, height);
      groups.push({ key: row.anchor, label: [row.title, row.detail].filter(Boolean).join(", "), y: height });
    }
    const measured = measureBlock?.(row);
    if (row.inline) {
      height += inlineHeights?.get(row.inline.id) ?? 48;
    } else if (measured !== undefined) {
      height += measured;
    } else if (wrap && (row.kind === "answer" || row.kind === "utterance")) {
      const words = wrap(row.title, row);
      lines.set(i, words);
      height += row.speaker
        ? 20 + speakerLabelHeight + words.length * paragraphLeading
        : 24 + words.length * (small ? 20 : 22) + (row.detail ? 20 : 0);
    } else
      height +=
        row.kind === "divider"
          ? 36
          : row.kind === "section" && !row.detail
            ? 38
            : row.detail
              ? small
                ? 61
                : 57
              : 44;
  }
  return { offsets, controlRows, height, anchors, groups, lines };
}
export function nearestGroup(groups: ReceiptLayout["groups"], offset: number) {
  let left = 0,
    right = groups.length;
  while (left < right) {
    const i = (left + right) >>> 1;
    if (groups[i]!.y <= offset) left = i + 1;
    else right = i;
  }
  return Math.max(0, left - 1);
}
export function receiptRange(
  layout: ReceiptLayout,
  scroll: number,
  height: number,
) {
  const offsets = layout.offsets;
  function endAt(value: number) {
    let lo = 0,
      hi = offsets.length;
    while (lo < hi) {
      const mid = (lo + hi) >>> 1;
      if (offsets[mid]! <= value) lo = mid + 1;
      else hi = mid;
    }
    return lo;
  }
  return { from: Math.max(0, endAt(scroll) - 1), to: endAt(scroll + height) };
}

// Ask adds selected record/pipeline context as a trailing JSON block. Preserve
// free-form user text (even an identical label in prose) when no block exists.
export function visibleAskPrompt(input: string) {
  let text = input;
  let selectedRecord = false;
  for (const kind of ["record context", "pipeline run"]) {
    const prefix = "\n\nSelected " + kind + ": ";
    const index = text.lastIndexOf(prefix);
    if (index < 0) continue;
    try {
      const data: unknown = JSON.parse(text.slice(index + prefix.length));
      if (!record(data)) continue;
      if (kind === "record context") {
        if (typeof data.app !== "string" || typeof data.tool !== "string" ||
          (typeof data.path !== "string" && typeof data.collection !== "string")) continue;
        selectedRecord = true;
      } else if (typeof data.id !== "string" || !Array.isArray(data.stages)) continue;
      text = text.slice(0, index);
    } catch { /* The label was part of the user's own message. */ }
  }
  return { text, selectedRecord };
}

export interface ReceiptGroup {
  conversation?: string;
  startsSegment?: boolean;
  key: string;
  at: number;
  label: string;
  detail?: string;
  entries: Entry[];
}
export function sectionGroups(
  receipt: Receipt,
  select: (row: Data, label: string, app: string, tool: string) => void,
  openRelated: (
    rows: Data[],
    name: string,
    app: string,
    tool: string,
    path: string,
  ) => void,
): ReceiptGroup[] {
  const groups: ReceiptGroup[] = [];
  const collections = new Map<number, ReceiptGroup>();
  for (const s of receipt.sections) {
    const entries: Entry[] = [];
    let detail: string | undefined;
    if (s.type === "batch") {
      const b = s.browse,
        p = s.page,
        start = b.prior.length * 10 + 1;
      const range = p.rows.length
        ? start +
          "–" +
          (start + p.rows.length - 1) +
          (p.total !== undefined ? " of " + p.total : "")
        : "No matching records";
      detail = [
        range,
        title(b.sort),
        ...Object.entries(b.filters).map(([k, v]) => title(k) + " · " + v),
      ]
        .filter(Boolean)
        .join(" · ");
      for (const row of p.rows) {
        const label = rowLabel(row, s.fields);
        entries.push({
          title: label,
          detail: s.fields
            .filter((k) => row[k] != null && summary(row[k]) !== label)
            .map((k) => title(k) + " · " + summary(row[k]))
            .join("     "),
          action: () => select(row, label, s.app, s.tool),
        });
      }
    } else {
      for (const k of s.fields) {
        const v = s.record[k];
        if (record(v))
          entries.push({
            title: title(k),
            detail: summary(v),
            action: () => select(v, title(k), s.app, s.tool),
          });
        else if (Array.isArray(v) && v.some(record))
          entries.push({
            title: title(k),
            detail: summary(v),
            action: () =>
              openRelated(
                v.filter(record),
                title(k),
                s.app,
                s.tool,
                "nested/" + s.id + "/" + k,
              ),
          });
        else
          entries.push({ title: summary(v), detail: title(k), kind: "answer" });
      }
    }
    const key = "section-" + s.id;
    const parent = s.type === "batch" && s.groupId !== undefined ? collections.get(s.groupId) : undefined;
    if (parent) {
      // A further cursor fetch adds rows to this collection. Its heading is
      // a scroll target for “next” and “previous” inside the same rail stop.
      parent.entries.push(
        { title: "", kind: "divider" },
        { title: s.label, detail, kind: "section", scrollAnchor: key },
        ...entries,
      );
    } else {
      const group = { key, at: s.at, label: s.label, detail, entries };
      groups.push(group);
      if (s.type === "batch") collections.set(s.id, group);
    }
  }
  return groups;
}
// Keep one stable rail address for adjacent messages. An actual intervening
// receipt (records, review or question) always starts a new reading segment.
export function organizeReceipt(items: readonly ReceiptGroup[]) {
  const groups: ReceiptGroup[] = [];
  const anchors = new Map<string,string>();
  const continuations = new Map<string,{previous?: string; next?: string}>();
  const latest = new Map<string,string>();
  for (const item of [...items].sort((a,b) => a.at - b.at)) {
    const prior = groups.at(-1);
    const thread = item.conversation;
    if (thread && prior?.conversation === thread && !item.startsSegment) {
      prior.entries.push(...item.entries);
      anchors.set(item.key, prior.key);
      continue;
    }
    groups.push({ ...item, entries: [...item.entries] });
    anchors.set(item.key, item.key);
    if (thread) {
      const previous = latest.get(thread);
      continuations.set(item.key, previous ? {previous} : {});
      if (previous) continuations.get(previous)!.next = item.key;
      latest.set(thread, item.key);
    }
  }
  return { groups, anchors, continuations };
}

export function flattenGroups(groups: ReceiptGroup[]): Entry[] {
  return groups
    .slice()
    .sort((a, b) => a.at - b.at)
    .flatMap((g, i) => [
      ...(i ? [{ kind: "divider" as const, title: "" }] : []),
      { title: g.label, detail: g.detail, kind: "section" as const, anchor: g.key },
      ...g.entries,
    ]);
}
