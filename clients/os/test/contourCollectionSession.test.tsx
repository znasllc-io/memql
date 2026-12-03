import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { Collection, type ReadInput } from "../contour/CollectionSession";
import { declaration, initialBrowse } from "../contour/collection";
import { Receipt } from "../contour/receipt";
import type { CanvasView } from "../contour/Canvas";
import type { Tool } from "../contour/scene";
let surface: CanvasView;
vi.mock("../contour/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    surface = view;
    return null;
  },
}));
afterEach(cleanup);
const tool: Tool = {
  app: "lab",
  name: "samplePage",
  kind: "query",
  collection: "samples",
  description: "",
  input: {
    properties: {
      sort: { type: "string", enum: ["newest", "oldest"] },
      type: { type: "string" },
      cursor: { type: "string" },
    },
  },
  output: {
    properties: {
      rows: {
        items: {
          properties: { title: { type: "string" }, type: { type: "string" } },
        },
      },
    },
  },
};
describe("collection receipt", () => {
  it("appends immutable batches, reuses cached pages, adds details, and never turns a filter into work", async () => {
    const receipt = new Receipt(),
      goal = vi.fn();
    let input: ReadInput | null = null;
    const request = vi.fn(
      async (_path: string, _method?: string, body?: unknown) => {
        const args = body as Record<string, string>;
        const n = args.cursor ? 10 : 0;
        return {
          rows: Array.from({ length: 10 }, (_, i) => ({
            title: "Specimen " + (i + n + 1),
            type: args.type ?? "unknown",
          })),
          cursor: n ? "" : "next-token",
        };
      },
    );
    render(
      <Collection
        place={{
          type: "collection",
          receiptId: "signed",
          app: tool.app,
          tool: tool.name,
          name: "Samples",
          browse: initialBrowse(declaration(tool)!),
        }}
        tool={tool}
        view={{ key: "view", heading: "" }}
        receipt={receipt}
        request={request}
        open={() => {}}
        register={(handler) => {
          input = handler;
        }}
        goal={goal}
        exchanges={[]}
        switchCollection={() => false}
      />,
    );
    expect(request).not.toHaveBeenCalled();
    const say = async (words: string) => {
      await act(async () => input!.submit(words));
    };
    await say("newest 10");
    await say("next 10");
    expect(request.mock.calls.map((c) => c[2])).toEqual([
      { sort: "newest" },
      { sort: "newest", cursor: "next-token" },
    ]);
    expect(receipt.sections).toHaveLength(2);
    expect(surface.entries?.some((e) => e.title === "Specimen 1")).toBe(true);
    await say("filter by type");
    expect(surface.command?.purpose).toBe("filter");
    await say("specimen");
    await say("show only type");
    expect(request).toHaveBeenCalledTimes(3);
    expect(receipt.sections).toHaveLength(4);
    expect(receipt.sections[0]?.fields).toContain("title");
    await say("open 1");
    expect(receipt.sections.at(-1)?.type).toBe("detail");
    expect(goal).not.toHaveBeenCalled();
    await say("amend the goal to label the selected sample");
    expect(goal).toHaveBeenCalledTimes(1);
  });
  it("aborts an in-flight request and does not retain its late response after access is removed", async () => {
    let resolve!: (value: unknown) => void;
    let active: AbortSignal | undefined;
    const receipt = new Receipt();
    const request = vi.fn(
      (
        _path: string,
        _method?: string,
        _body?: unknown,
        signal?: AbortSignal,
      ) => {
        active = signal;
        return new Promise<unknown>((ok) => {
          resolve = ok;
        });
      },
    );
    const rendered = render(
      <Collection
        place={{
          type: "collection",
          receiptId: "old",
          app: tool.app,
          tool: tool.name,
          name: "Samples",
          browse: { ...initialBrowse(declaration(tool)!), started: true },
        }}
        tool={tool}
        view={{ key: "view", heading: "" }}
        receipt={receipt}
        request={request}
        open={() => {}}
        register={() => {}}
        goal={() => {}}
        exchanges={[]}
        switchCollection={() => false}
      />,
    );
    await waitFor(() => expect(request).toHaveBeenCalledTimes(1));
    rendered.unmount();
    expect(active?.aborted).toBe(true);
    await act(async () =>
      resolve({ rows: [{ title: "Private" }], cursor: "" }),
    );
    expect(receipt.sections).toEqual([]);
    expect(receipt.pages.size).toBe(0);
  });
});
