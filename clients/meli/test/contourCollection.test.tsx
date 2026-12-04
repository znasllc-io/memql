import { describe, expect, it } from "vitest";
import { toolsOf } from "../src/scene";
import {
  declaration,
  discoverBrowse,
  initialBrowse,
  localPage,
  localSpec,
  pageArgs,
  readCommand,
  validatedPage,
} from "../src/collection";
import {
  Receipt,
  flattenGroups,
  organizeReceipt,
  visibleAskPrompt,
  nearestGroup,
  receiptLayout,
  receiptRange,
  sectionGroups,
} from "../src/receipt";
const native = toolsOf({
  tools: [
    {
      name: "newCollection",
      tags: ["app:new", "kind:query", "collection:widgets"],
      inputs: {
        properties: {
          request: {
            properties: {
              sort: { type: "string", enum: ["newest", "oldest"] },
              kind: { type: "string" },
              cursor: { type: "string" },
            },
          },
        },
      },
      outputs: {
        properties: {
          rows: {
            items: {
              properties: {
                title: { type: "string" },
                kind: { type: "string" },
                secret: { type: "string" },
              },
            },
          },
        },
      },
    },
  ],
})[0]!;
const spec = declaration(native)!,
  first = initialBrowse(spec, { kind: "image", untrusted: "ignored" });
describe("adaptive read sessions", () => {
  it("discovers an authorized unknown collection from its advertised contract", () => {
    expect(spec.fields).toEqual(["title", "kind"]);
    expect(Object.keys(spec.filters)).toEqual(["kind"]);
    expect(declaration({ ...native, kind: "mutation" })).toBeNull();
    expect(discoverBrowse("show me the latest 10 widgets", [native])).toEqual({
      tool: native,
      sort: "newest",
    });
    expect(discoverBrowse("deploy these widgets", [native])).toBeUndefined();
    expect(discoverBrowse("list widgets", [])).toBeUndefined();
  });
  it("sends exact cursor and filter scope and rejects protocol violations", () => {
    expect(pageArgs({ ...first, cursor: "opaque" }, spec)).toEqual({
      kind: "image",
      sort: "newest",
      cursor: "opaque",
    });
    expect(() =>
      validatedPage({ rows: Array(11).fill({}), cursor: "" }, first),
    ).toThrow();
    expect(() =>
      validatedPage(
        { rows: [{ title: "x" }], cursor: "opaque" },
        { ...first, cursor: "opaque" },
      ),
    ).toThrow();
    expect(() => validatedPage({ rows: [], cursor: "more" }, first)).toThrow();
    expect(
      validatedPage({ rows: [{ title: "x" }], cursor: "" }, first),
    ).toEqual({ rows: [{ title: "x" }], cursor: "" });
  });
  it("parses typed and transcribed browsing as reads and separates goal requests", () => {
    expect(readCommand("please show me the next ten widgets", spec).type).toBe(
      "next",
    );
    expect(readCommand("filter by kind", spec)).toEqual({
      type: "filter",
      key: "kind",
      value: undefined,
    });
    expect(readCommand("filter by kind is Report", spec)).toEqual({
      type: "filter",
      key: "kind",
      value: "Report",
    });
    expect(readCommand("show only title and kind", spec)).toEqual({
      type: "columns",
      keys: ["title", "kind"],
    });
    expect(readCommand("filter by planet Mars", spec).type).toBe("error");
    expect(
      readCommand("amend the goal to publish this report", spec).type,
    ).toBe("goal");
  });
  it("uses unambiguous spoken names for declared identity filters while preserving exact IDs", () => {
    const scoped = {
      ...spec,
      filters: { ...spec.filters, pipelineId: { type: "string" } },
    };
    expect(readCommand("filter by pipeline", scoped)).toEqual({
      type: "filter",
      key: "pipelineId",
      value: undefined,
    });
    expect(readCommand("filter by pipeline V1:MyKey", scoped)).toEqual({
      type: "filter",
      key: "pipelineId",
      value: "V1:MyKey",
    });
    expect(
      readCommand("filter by pipeline alpha", {
        ...scoped,
        filters: { ...scoped.filters, pipeline: { type: "string" } },
      }),
    ).toEqual({ type: "filter", key: "pipeline", value: "alpha" });
  });
  it("only offers chronological order when loaded nested records support it", () => {
    const rows = Array.from({ length: 24 }, (_, i) => ({
      name: "r" + i,
      createdAt: new Date(2026, 0, i + 1).toISOString(),
    }));
    const local = localSpec("rows", rows, {});
    expect(local.sorts).toEqual(["newest", "oldest"]);
    expect(localPage(rows, local, initialBrowse(local)).rows[0]).toEqual(
      rows[23],
    );
    expect(
      localPage(rows, local, { ...initialBrowse(local), cursor: "20" }),
    ).toMatchObject({ total: 24, cursor: "" });
    expect(localSpec("rows", [{ name: "item" }], {}).sorts).toEqual([]);
  });
  it("keeps separate fields and scoped rows for each batch and selected record, and drops revoked data", () => {
    const r = new Receipt();
    const row = { title: "Record one", kind: "report" },
      p = { rows: [row], cursor: "" };
    r.add({
      type: "batch",
      app: "new",
      tool: "browse",
      label: "Widgets",
      page: p,
      browse: first,
      fields: ["title"],
    });
    r.add({
      type: "batch",
      app: "new",
      tool: "browse",
      label: "Widgets",
      page: p,
      browse: { ...first, filters: { kind: "report" } },
      fields: ["kind", "title"],
    });
    r.add({
      type: "detail",
      app: "other",
      tool: "person",
      label: "Dana",
      record: { name: "Dana" },
      fields: ["name"],
    });
    r.pages.set("cursor", p);
    const groups = sectionGroups(
      r,
      () => {},
      () => {},
    );
    expect(groups).toHaveLength(3);
    const section = flattenGroups(groups).find(entry => entry.anchor === groups[1]!.key)!;
    expect(section.title).toBe("Widgets");
    expect(section.detail).toContain("Kind · report");
    expect(section.detail).toContain("1–1");
    const layout = receiptLayout([section], true);
    expect(layout.height).toBeGreaterThan(receiptLayout([{ ...section, detail: undefined }], true).height);
    expect(layout.groups[0]!.label).toContain("Kind · report");
    expect(groups[0]?.entries[0]?.title).toBe("Record one");
    expect(groups[1]?.entries[0]?.title).toBe("report");
    r.prune(new Set(["new/browse"]));
    expect(r.sections).toHaveLength(2);
    expect(r.pages.size).toBe(0);
  });
  it("indexes thousands of virtualized receipt groups and keeps every response line", () => {
    const groups = Array.from({ length: 2500 }, (_, i) => ({
      key: "g" + i,
      at: i,
      label: "Group " + i,
      entries: [{ title: "a very long answer", kind: "answer" as const }],
    }));
    const flat = flattenGroups(groups),
      geometry = receiptLayout(flat, true, () => ["a very", "long answer"]);
    const y = geometry.anchors.get("g1999")!;
    expect(nearestGroup(geometry.groups, y + 4)).toBe(1999);
    const { from, to } = receiptRange(geometry, y, 550);
    expect(to - from).toBeLessThan(17);
    expect(flat[from]?.anchor).toBe("g1999");
    expect(geometry.lines.get(from + 1)).toHaveLength(2);
  });
});

it("groups chronological Ask turns and links only segments of the same conversation across real work", () => {
  const turn = (key: string, at: number, conversation?: string, startsSegment = false) => ({
    key, at, label: conversation ? "Conversation" : "Plan review", conversation, startsSegment,
    entries: [{ title: key }],
  });
  const receipt = organizeReceipt([
    turn("after", 4, "mine"), turn("first", 1, "mine"), turn("review", 3),
    turn("follow-up", 2, "mine"), turn("fresh", 5, "another"), turn("third", 6, "mine", true),
  ]);
  expect(receipt.groups.map(g => g.key)).toEqual(["first", "review", "after", "fresh", "third"]);
  expect(receipt.groups[0]?.entries.map(e => e.title)).toEqual(["first", "follow-up"]);
  expect(receipt.anchors.get("follow-up")).toBe("first");
  expect([...receipt.continuations]).toEqual([
    ["first", {next: "after"}], ["after", {previous: "first", next: "third"}],
    ["fresh", {}], ["third", {previous: "after"}],
  ]);
  const original = 'Literal text\n\nSelected record context: not metadata';
  expect(visibleAskPrompt(original)).toEqual({text: original, selectedRecord: false});
  const withSelection = original + '\n\nSelected record context: {"app":"settings","tool":"read","path":"root"}';
  expect(visibleAskPrompt(withSelection)).toEqual({text: original, selectedRecord: true});
});
