import { act, cleanup, render, waitFor } from "@testing-library/react";
import { webcrypto } from "node:crypto";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { GeneratedUtility, type UtilityItem } from "../src/GeneratedUtility";
import type { CanvasView } from "../src/Canvas";
import { contentOf, shapeHash, type Scene } from "../src/scene";

let surface: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    surface = view;
    return null;
  },
}));
beforeEach(() => vi.stubGlobal("crypto", webcrypto));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const view: CanvasView = {
  key: "route",
  heading: "Services",
  actions: [{ label: "Search", invoke: () => {} }],
};
const schema = {
  type: "array",
  items: {
    type: "object",
    properties: { name: { type: "string" }, category: { type: "string" } },
  },
};
function choices() {
  return (
    surface.deck?.choices.items ??
    surface.entries!.flatMap((e) => e.choices?.items ?? [])
  );
}
function layout() {
  return (
    surface.deck?.choices.layout ??
    surface.entries!.find((e) => e.choices)?.choices!.layout
  );
}
function scenes() {
  const current = new Map<string, Scene>();
  const rejected = new Map<string, Scene[]>();
  const request = vi.fn(
    async (path: string, method = "GET", body?: unknown) => {
      const pref = body as {
          scene: Scene;
          replacement?: Scene;
          action?: string;
        },
        key = path.replace(/\/feedback$/, "");
      if (method === "GET")
        return {
          scene: current.get(key) ?? null,
          rejected: rejected.get(key) ?? [],
        };
      if (method === "PUT") current.set(key, pref.scene);
      else if (method === "POST") {
        if (pref.action === "dislike")
          rejected.set(key, [...(rejected.get(key) ?? []), pref.scene]);
        current.set(key, pref.replacement ?? pref.scene);
      }
      return null;
    },
  );
  return { request, current, rejected };
}
const items = (): UtilityItem[] => [
  {
    id: "one",
    data: { name: "Same label", category: "Operators" },
    open: vi.fn(),
    selected: false,
  },
  {
    id: "two",
    data: { name: "Same label", category: "Developers" },
    open: vi.fn(),
    selected: true,
  },
  { id: "three", data: { name: "Unavailable", category: "Operators" } },
];
describe("generated utility views", () => {
  it("loads and persists only a layout descriptor; stable item IDs stay bound to live authorized actions", async () => {
    const { request } = scenes(),
      rows = items();
    const ui = (items: UtilityItem[]) => (
      <GeneratedUtility
        scope="services"
        items={items}
        request={request}
        schema={schema}
        view={view}
        receiptId="test-receipt"
      />
    );
    const { rerender } = render(ui(rows));
    await waitFor(() =>
      expect(surface.feedbackActions![0]?.disabled).toBe(false),
    );
    expect(layout()).toBe("grid");
    expect(surface.deck?.noun).toBe("Services");
    expect(surface.receipt).toBeUndefined();
    act(() => surface.deck!.selectStart(1, { limit: 1 }));
    expect(surface.deck).toMatchObject({ start: 1, limit: 1 });
    expect(surface.actions).toEqual(view.actions);
    expect(
      choices().filter((choice) => choice.title === "Same label"),
    ).toHaveLength(2);
    expect(choices().find((choice) => choice.id === "two")).toMatchObject({
      selected: true,
      group: "Developers",
    });
    expect(
      choices().find((choice) => choice.id === "three")!.action,
    ).toBeUndefined();
    const former = choices().find((choice) => choice.id === "two")!.action!;
    act(() => former());
    expect(rows[1]!.open).toHaveBeenCalledOnce();
    const replacement = vi.fn();
    rerender(ui([{ ...rows[0]!, open: replacement, selected: true }]));
    expect(choices().map((choice) => choice.id)).toEqual(["one"]);
    expect(choices()[0]?.selected).toBe(true);
    act(() => former());
    act(() => choices()[0]!.action!());
    expect(rows[1]!.open).toHaveBeenCalledOnce();
    expect(replacement).toHaveBeenCalledOnce();
    expect(request.mock.calls.map(([, m]) => m)).toEqual(["GET", "GET", "PUT"]);
    const writes = JSON.stringify(request.mock.calls);
    expect(writes).not.toMatch(
      /Same label|Operators|Developers|test-receipt|Unavailable/,
    );
  });
  it("keeps the original layout reachable while its replacement saves and finishes in the background", async () => {
    const saved = scenes();
    let release!: () => void;
    const writing = new Promise<void>((done) => {
      release = done;
    });
    const request = vi.fn(
      async (path: string, method = "GET", body?: unknown) => {
        if (method === "POST") await writing;
        return saved.request(path, method, body);
      },
    );
    const props = {
      scope: "settings",
      items: items(),
      schema,
      view: { ...view, heading: "Settings" },
    };
    render(<GeneratedUtility {...props} request={request} />);
    await waitFor(() =>
      expect(surface.feedbackActions![2]?.disabled).toBe(false),
    );
    const original = layout();
    act(() => surface.feedbackActions![2]!.invoke());
    const note = "Just select a different view for Settings please";
    let completion: unknown;
    act(() => {
      completion = surface.command!.submit(note);
    });
    const turn = surface.deck!.trail!;
    expect(surface.command).toBeUndefined();
    expect(surface.deck!.notice).toBeUndefined();
    expect(surface.deck!.progress).toMatchObject({ state: "loading" });
    expect(turn.active).toBe(1);
    expect(turn.groups[1]?.label).toContain(note);
    expect(
      request.mock.calls.filter(([, method]) => method === "POST"),
    ).toHaveLength(1);
    act(() => turn.groups[0]!.open());
    expect(surface.deck!.trail!.active).toBe(0);
    expect(surface.deck!.progress).toBeUndefined();
    expect(layout()).toBe(original);
    await act(async () => {
      release();
      await completion;
    });
    expect(surface.deck!.trail!.active).toBe(0);
    expect(layout()).toBe(original);
    act(() => surface.deck!.trail!.groups[1]!.open());
    expect(surface.deck!.progress).toBeUndefined();
    expect(surface.deck!.trail!.groups).toHaveLength(2);
    expect(layout()).not.toBe(original);
    expect(surface.message).toBeUndefined();
    expect(JSON.stringify(saved.request.mock.calls)).not.toContain(note);
  });

  it("keeps an unsuccessful save in its revision and retries it without adding another stop", async () => {
    const saved = scenes();
    let fail = true;
    const request = async (path: string, method = "GET", body?: unknown) => {
      if (method === "POST" && fail) throw new TypeError("unavailable");
      return saved.request(path, method, body);
    };
    render(
      <GeneratedUtility
        scope="settings"
        items={items()}
        schema={schema}
        view={view}
        request={request}
      />,
    );
    await waitFor(() =>
      expect(surface.feedbackActions![2]?.disabled).toBe(false),
    );
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () => surface.command!.submit("use a vertical list"));
    expect(surface.deck!.progress).toMatchObject({ state: "error" });
    const id = surface.deck!.progress!.id;
    expect(surface.deck!.notice).toBeUndefined();
    expect(surface.deck!.trail!.groups).toHaveLength(2);
    fail = false;
    act(() =>
      surface
        .deck!.controls.find((action) => action.label === "Try again")!
        .invoke(),
    );
    expect(surface.deck!.progress).toMatchObject({ state: "loading", id });
    await waitFor(() => expect(surface.deck!.progress).toBeUndefined());
    expect(layout()).toBe("stack");
    expect(surface.deck!.trail!.groups).toHaveLength(2);
  });

  it("completes a layout for one search without replacing a different search the user returned to", async () => {
    const saved = scenes();
    let done!: () => void;
    const writing = new Promise<void>((resolve) => {
      done = resolve;
    });
    const request = async (path: string, method = "GET", body?: unknown) => {
      if (method === "POST") await writing;
      return saved.request(path, method, body);
    };
    const ui = (active: number) => (
      <GeneratedUtility
        scope="settings"
        items={items()}
        schema={schema}
        view={view}
        request={request}
        pagination={{
          noun: "Settings",
          start: 0,
          selectStart: vi.fn(),
          sourceKey: "search-" + active,
          trail: {
            active,
            authorityKey: "local",
            groups: ["All", "Operators"].map((label, i) => ({
              id: "search-" + i,
              label,
              start: 0,
              open: vi.fn(),
            })),
          },
        }}
      />
    );
    const { rerender } = render(ui(0));
    await waitFor(() =>
      expect(surface.feedbackActions![2]?.disabled).toBe(false),
    );
    const original = layout();
    rerender(ui(1));
    act(() => surface.feedbackActions![2]!.invoke());
    let completion: unknown;
    act(() => {
      completion = surface.command!.submit("use a list");
    });
    rerender(ui(0));
    expect(surface.deck!.progress).toBeUndefined();
    await act(async () => {
      done();
      await completion;
    });
    expect(layout()).toBe(original);
    expect(surface.deck!.trail!.active).toBe(0);
    rerender(ui(1));
    expect(layout()).toBe("stack");
    expect(surface.deck!.trail!.active).toBe(2);
  });

  it("fits legacy receipt batches into the revision rail when one is regenerated", async () => {
    const { request } = scenes();
    render(
      <GeneratedUtility
        scope="legacy"
        items={items()}
        schema={schema}
        view={view}
        request={request}
        batches={[
          { title: "First batch", anchor: "first", ids: ["one", "two"] },
        ]}
      />,
    );
    await waitFor(() =>
      expect(surface.feedbackActions![2]?.disabled).toBe(false),
    );
    expect(surface.deck).toBeUndefined();
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () => surface.command!.submit("use a list"));
    const deck = surface.deck!;
    expect(deck.trail!.groups).toHaveLength(2);
    expect(deck.sections?.[0]).toMatchObject({
      noun: "First batch",
      choices: { layout: "stack" },
    });
    act(() => deck.trail!.groups[0]!.open());
    expect(surface.deck!.sections?.[0]).toMatchObject({
      noun: "First batch",
      choices: { layout: "grid" },
    });
  });

  it("uses an annotated feedback command to regenerate, persists a rejected choice, and restores the replacement", async () => {
    const { request } = scenes(),
      rows = items();
    const props = { scope: "settings", items: rows, request, schema, view };
    const { unmount } = render(<GeneratedUtility {...props} />);
    await waitFor(() =>
      expect(surface.feedbackActions![2]?.disabled).toBe(false),
    );
    const action = (label: string) =>
      surface.feedbackActions!.find((a) => a.label === label)!.invoke();
    act(() => action("Dislike visual"));
    expect(surface.command?.label).toBe("Dislike");
    expect(request.mock.calls.some(([, method]) => method === "POST")).toBe(
      false,
    );
    await act(async () => surface.command!.submit("group by nonexistent"));
    expect(surface.message).toMatch(/no groupable field/i);
    expect(layout()).toBe("grid");
    await act(async () =>
      surface.command!.submit("use a vertical list and compact rows"),
    );
    expect(
      request.mock.calls.filter(([, method]) => method === "POST"),
    ).toHaveLength(1);
    expect(layout()).toBe("stack");
    expect(choices().find((c) => c.id === "two")?.selected).toBe(true);
    expect(surface.deck?.choices.density).toBe("compact");
    unmount();
    render(
      <GeneratedUtility
        {...props}
        items={[...rows].reverse()}
        receiptId="another"
      />,
    );
    await waitFor(() =>
      expect(surface.feedbackActions![2]?.disabled).toBe(false),
    );
    expect(layout()).toBe("stack");
    const gets = request.mock.calls.filter(([, m]) => m === "GET");
    expect(
      gets
        .slice(0, 2)
        .map(([key]) => key)
        .sort(),
    ).toEqual(
      gets
        .slice(2)
        .map(([key]) => key)
        .sort(),
    );
    act(() => action("Like visual"));
    act(() => surface.command!.cancel());
    expect(request.mock.calls.filter(([, m]) => m === "POST")).toHaveLength(1);
    expect(surface.command).toBeUndefined();
  });
  it("accepts plain vote reasons and applies supported instructions in a vote without persisting the prose", async () => {
    const { request } = scenes();
    render(
      <GeneratedUtility
        scope="settings"
        items={items()}
        request={request}
        schema={schema}
        view={view}
      />,
    );
    await waitFor(() =>
      expect(surface.feedbackActions![0]!.disabled).toBe(false),
    );
    const begin = (index: number) =>
      act(() => surface.feedbackActions![index]!.invoke());
    const votes = () =>
      request.mock.calls.filter(([, method]) => method === "POST");
    begin(0);
    await act(async () => surface.command!.submit("The grid is easy to scan"));
    expect(surface.message).toBe("Like saved.");
    expect(votes()[0]![2]).toMatchObject({ action: "like" });
    expect(votes()[0]![2]).not.toHaveProperty("replacement");
    begin(1);
    await act(async () => surface.command!.submit("use a pie chart"));
    expect(surface.command?.label).toBe("Dislike");
    expect(votes()).toHaveLength(1);
    await act(async () => surface.command!.submit("too crowded"));
    expect(surface.message).toBe("Dislike saved.");
    expect(layout()).toBe("stack");
    begin(0);
    await act(async () =>
      surface.command!.submit("nice to read, more spacing"),
    );
    expect(votes()[2]![2]).toMatchObject({
      action: "like",
      replacement: { layout: { sectionGap: "wide" } },
    });
    expect(JSON.stringify(votes())).not.toMatch(
      /easy to scan|too crowded|nice to read/,
    );
    begin(2);
    await act(async () => surface.command!.submit("easy to scan"));
    expect(surface.command).toBeUndefined();
    expect(surface.deck?.progress?.state).toBe("error");
    expect(votes()).toHaveLength(3);
  });
  it("keeps declared section labels when only one category is authorized or matched", async () => {
    const { request } = scenes();
    const schema = {
      type: "array",
      items: {
        properties: {
          name: { type: "string" },
          description: { type: "string" },
          section: { type: "string", enum: ["Appearance", "Workspace"] },
        },
      },
    };
    const modes = [
      {
        id: "paper",
        data: {
          name: "Paper",
          description: "Dark ink on warm paper.",
          section: "Appearance",
        },
      },
      {
        id: "ink",
        data: {
          name: "Ink",
          description: "Light ink on a dark canvas.",
          section: "Appearance",
        },
      },
    ];
    const renderItems = (options: UtilityItem[]) => (
      <GeneratedUtility
        scope="settings"
        sectionField="section"
        items={options}
        request={request}
        schema={schema}
        view={view}
      />
    );
    const { rerender } = render(renderItems(modes));
    await waitFor(() =>
      expect(surface.feedbackActions![0]!.disabled).toBe(false),
    );
    expect(choices().map((c) => [c.detail, c.group])).toEqual([
      ["Dark ink on warm paper.", "Appearance"],
      ["Light ink on a dark canvas.", "Appearance"],
    ]);
    rerender(
      renderItems([
        ...modes,
        {
          id: "workspace",
          data: {
            name: "Workspace settings",
            description: "Configure your workspace.",
            section: "Workspace",
          },
        },
      ]),
    );
    expect(choices().map((c) => [c.detail, c.group])).toEqual([
      ["Dark ink on warm paper.", "Appearance"],
      ["Light ink on a dark canvas.", "Appearance"],
      ["Configure your workspace.", "Workspace"],
    ]);
    expect(
      request.mock.calls.filter(([, method]) => method === "GET"),
    ).toHaveLength(2);
  });
  it("keeps shapes and selection usable while the preference store is offline, and retries a failed read once upon reconnect", async () => {
    const { request } = scenes(),
      options = items(),
      scope = "services";
    request.mockRejectedValueOnce(
      Object.assign(new Error("Unavailable"), { status: 503 }),
    );
    const ui = (items: UtilityItem[]) => (
      <GeneratedUtility
        scope={scope}
        items={items}
        request={request}
        schema={schema}
        view={view}
      />
    );
    const { rerender } = render(ui([]));
    expect(surface.feedbackActions?.map((a) => [a.label, a.disabled])).toEqual([
      ["Like visual", true],
      ["Dislike visual", true],
      ["Regenerate visual", true],
    ]);
    expect(request).not.toHaveBeenCalled();
    rerender(ui(options));
    await waitFor(() => expect(surface.message).toBeInstanceOf(Error));
    expect(layout()).toBe("grid");
    act(() => choices().find((c) => c.id === "two")!.action!());
    expect(options[1]!.open).toHaveBeenCalledOnce();
    expect(surface.feedbackActions!.every((a) => a.disabled)).toBe(true);
    act(() => {
      window.dispatchEvent(new Event("online"));
      window.dispatchEvent(new Event("focus"));
    });
    await waitFor(() =>
      expect(surface.feedbackActions![0]!.disabled).toBe(false),
    );
    expect(request.mock.calls.map(([, m]) => m)).toEqual([
      "GET",
      "GET",
      "GET",
      "GET",
      "PUT",
    ]);
    rerender(ui([]));
    expect(surface.feedbackActions).toHaveLength(3);
    expect(surface.feedbackActions!.every((a) => a.disabled)).toBe(true);
    expect(choices()).toEqual([]);
  });
  it("uses one choice deck, honors measured offsets for semantic input, and preserves live controls without creating receipt sections", async () => {
    const { request } = scenes(),
      options = Array.from({ length: 60 }, (_, i) => ({
        id: "opt-" + i,
        data: { name: "Option " + i },
        selected: i === 7,
      }));
    const selectStart = vi.fn(),
      register = vi.fn(),
      save = vi.fn();
    const props = {
      scope: "apps",
      view: { ...view, context: "neutral" },
      schema,
      request,
    };
    const ui = (items: UtilityItem[], start: number, enabled = true) => (
      <GeneratedUtility
        {...props}
        items={items}
        pagination={{
          start,
          noun: "Apps",
          selectStart,
          register,
          sourceKey: "term",
        }}
        controls={{
          save: { label: "Save", disabled: !enabled, invoke: save },
          cancel: { label: "Cancel", invoke: vi.fn() },
        }}
      />
    );
    const { rerender } = render(ui(options, 0));
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    expect(surface.entries).toEqual([]);
    expect(surface.receipt).toBeUndefined();
    expect(surface.deck?.limit).toBeUndefined();
    expect(surface.deck?.controls.map((c) => [c.label, c.emphasis])).toEqual([
      ["Cancel", "secondary"],
      ["Save", "primary"],
    ]);
    expect(surface.deck?.choices.items).toHaveLength(60);
    const oldSave = surface.deck!.controls.find(
      (c) => c.label === "Save",
    )!.invoke;
    surface.deck!.onPages!([0, 17, 34, 50], 0);
    const step = register.mock.calls.at(-1)![0]!;
    expect(step("previous")).toBe(false);
    expect(step("next")).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(17);
    expect(step("next", 10)).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(17, { origin: 17, limit: 10 });
    // Resizing the viewport publishes new boundaries without replacing the
    // registered command. Numeric steps must read the new measured end.
    surface.deck!.onPages!([0, 9, 21, 33, 45, 57], 0);
    expect(step("next", 10)).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(9, { origin: 9, limit: 10 });
    expect(step("show", 100)).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(0, { origin: 0, limit: 24 });
    rerender(ui(options, 17));
    surface.deck!.onPages!([0, 10, 17, 27, 37, 47, 57], 2);
    expect(register.mock.calls.at(-1)![0]!("previous", 4)).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(16, { origin: 17, limit: 4 });
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () =>
      surface.command!.submit("put actions above the choices"),
    );
    expect(surface.deck?.progress?.message).toMatch(/below the choices/);
    expect(surface.deck?.notice).toBeUndefined();
    act(() =>
      surface
        .deck!.controls.find((a) => a.label === "Revise request")!
        .invoke(),
    );
    await act(async () =>
      surface.command!.submit("show 3 per page and show dividers"),
    );
    expect(surface.deck?.limit).toBe(3);
    expect(surface.deck?.choices).toMatchObject({
      layout: "stack",
      dividers: "line",
    });
    expect(
      surface.deck?.choices.items.find((c) => c.id === "opt-7")?.selected,
    ).toBe(true);
    expect(surface.context).toBe("neutral");
    const post = request.mock.calls.find(([, m]) => m === "POST")?.[2];
    expect(post).toMatchObject({
      replacement: { layout: { pageSize: 3, rowDividers: "line" } },
    });
    expect(JSON.stringify(post)).not.toMatch(
      /opt-7|Option 7|Save|Cancel|invoke/,
    );
    rerender(ui([], 0, false));
    expect(surface.deck?.choices.items).toEqual([]);
    expect(surface.deck?.controls).toHaveLength(2);
    act(() => oldSave());
    expect(save).not.toHaveBeenCalled();
  });
  it("shares one saved fit across searches, empty matches and temporary limits, and changes it on regeneration", async () => {
    const { request } = scenes();
    const selectStart = vi.fn();
    const rows = items();
    const ui = (shown: UtilityItem[], query: string, limit?: number) => (
      <GeneratedUtility
        scope="services"
        items={shown}
        request={request}
        schema={schema}
        view={view}
        pagination={{
          noun: "Services",
          start: 0,
          sourceKey: query,
          limit,
          selectStart,
        }}
      />
    );
    const { rerender, unmount } = render(ui(rows, ""));
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    const original = surface.deck!.fitKey;
    expect(original).toBeTruthy();
    rerender(ui(rows.slice(0, 1), "one", 2));
    expect(surface.deck!.fitKey).toBe(original);
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () =>
      surface.command!.submit("use a vertical list and compact rows"),
    );
    const revised = surface.deck!.fitKey;
    expect(revised).toBeTruthy();
    expect(revised).not.toBe(original);
    rerender(ui([], "no matches"));
    expect(surface.deck!.fitKey).toBe(revised);
    expect(surface.deck!.choices.items).toEqual([]);
    rerender(ui(rows, ""));
    expect(surface.deck!.fitKey).toBe(revised);
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    expect(surface.deck!.fitKey).toBe(revised);
    unmount();
    render(ui(rows, ""));
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    expect(surface.deck!.fitKey).toBe(revised);
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () => surface.command!.submit("show 4 per page"));
    expect(surface.deck!.fitKey).not.toBe(revised);
  });
  it("ignores a previous search's measurements until the current fit arrives and keeps a visible staged choice during reflow", async () => {
    const { request } = scenes(),
      selectStart = vi.fn(),
      register = vi.fn();
    const items = Array.from({ length: 50 }, (_, i) => ({
      id: "entry" + i,
      data: { name: "Item " + i },
      selected: i === 9,
    }));
    const ui = (query: string) => (
      <GeneratedUtility
        scope="apps"
        items={items}
        request={request}
        schema={schema}
        view={view}
        pagination={{
          noun: "Apps",
          start: 0,
          sourceKey: query,
          selectStart,
          register,
        }}
      />
    );
    const { rerender } = render(ui(""));
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    surface.deck!.onPages!([0, 14, 26, 40], 0);
    rerender(ui("new"));
    expect(register.mock.calls.at(-1)![0]!("next")).toBe(false);
    surface.deck!.onPages!([0, 12, 24, 36, 48], 0);
    expect(register.mock.calls.at(-1)![0]!("next")).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(12);
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () => surface.command!.submit("3 apps per page"));
    expect(selectStart).toHaveBeenLastCalledWith(9, {});
  });
  it("reuses a legacy visual while allowing measured capacity and preserves an explicitly saved six on remount", async () => {
    const { request, current } = scenes(),
      options = items();
    const shape = contentOf(
      options.map((item) => item.data),
      schema,
    );
    const oldKey =
      "/meli/scenes/" + (await shapeHash("utility/apps", schema, shape));
    const old: Scene = {
      version: 1,
      kind: "collection",
      fields: ["name", "category"],
      accent: "fern",
      parts: [{ type: "records", fields: ["name", "category"] }],
      layout: { pageSize: 6, rowDensity: "compact", rowDividers: "line" },
    };
    current.set(oldKey, old);
    const ui = (
      <GeneratedUtility
        scope="apps"
        items={options}
        view={view}
        request={request}
        schema={schema}
        pagination={{ start: 0, noun: "Apps", selectStart: vi.fn() }}
      />
    );
    const { unmount } = render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    expect(surface.deck?.limit).toBeUndefined();
    expect(surface.deck?.choices).toMatchObject({
      layout: "stack",
      density: "compact",
      dividers: "line",
    });
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () => surface.command!.submit("show 6 per page"));
    expect(surface.deck?.limit).toBe(6);
    expect(current.get(oldKey)).toEqual(old);
    unmount();
    render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    expect(surface.deck?.limit).toBe(6);
    expect(surface.deck?.choices.dividers).toBe("line");
  });
  it("keeps legacy exclusions after registering and reopening a deck, while honoring a newer selected layout", async () => {
    const { request, current, rejected } = scenes(),
      options = items();
    const shape = contentOf(
      options.map((item) => item.data),
      schema,
    );
    const legacy =
      "/meli/scenes/" + (await shapeHash("utility/apps", schema, shape));
    const active =
      "/meli/scenes/" + (await shapeHash("utility/apps/deck", schema, shape));
    const fields = ["name", "category"];
    const old: Scene = {
      version: 1,
      kind: "collection",
      accent: "fern",
      fields,
      parts: [{ type: "summary", fields }],
      layout: { pageSize: 6 },
    };
    const declined: Scene = { ...old, parts: [{ type: "records", fields }] };
    current.set(legacy, old);
    rejected.set(legacy, [declined]);
    const ui = (
      <GeneratedUtility
        scope="apps"
        schema={schema}
        items={options}
        view={view}
        request={request}
        pagination={{ start: 0, noun: "Apps", selectStart: vi.fn() }}
      />
    );
    const first = render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    expect(current.has(active)).toBe(true);
    first.unmount();
    const second = render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions![2]!.disabled).toBe(false),
    );
    act(() => surface.feedbackActions![2]!.invoke());
    await act(async () => surface.command!.submit("use a list"));
    expect(surface.deck?.progress?.message).toMatch(/previously disliked/);
    expect(request.mock.calls.some(([, method]) => method === "POST")).toBe(
      false,
    );
    second.unmount();
    // A genuine later selection in the new scope takes precedence.
    current.set(active, { ...declined, layout: {} });
    render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions![0]!.disabled).toBe(false),
    );
    expect(surface.deck?.choices.layout).toBe("stack");
    act(() => surface.feedbackActions![0]!.invoke());
    await act(async () => surface.command!.submit("list"));
    expect(surface.message).toBe("Like saved.");
    expect(
      request.mock.calls.filter(([, method]) => method === "POST"),
    ).toHaveLength(1);
  });
  it("preserves the local search command, receipt anchors and the distinct utility schema scopes", async () => {
    const { request } = scenes(),
      rows = items();
    const find = {
      id: 1,
      label: "Search",
      purpose: "filter" as const,
      busy: false,
      submit: vi.fn(),
      cancel: vi.fn(),
    };
    const props = {
      items: rows,
      request,
      schema,
      view: { ...view, command: find, receipt: { anchor: "two" } },
      batches: [
        { anchor: "one", title: "First", ids: ["one"] },
        { anchor: "two", title: "Second", ids: ["three", "revoked"] },
      ],
    };
    const { rerender } = render(<GeneratedUtility {...props} scope="apps" />);
    await waitFor(() =>
      expect(request.mock.calls.filter(([, m]) => m === "PUT")).toHaveLength(1),
    );
    expect(surface.command).toBe(find);
    expect(surface.feedbackActions?.every((a) => a.disabled)).toBe(true);
    expect(surface.entries?.map((e) => e.anchor ?? e.kind)).toEqual([
      "one",
      "divider",
      "two",
    ]);
    expect(choices().map((choice) => choice.id)).toEqual(["one", "three"]);
    rerender(<GeneratedUtility {...props} scope="settings" />);
    await waitFor(() =>
      expect(request.mock.calls.filter(([, m]) => m === "PUT")).toHaveLength(2),
    );
    const gets = request.mock.calls.filter(([, m]) => m === "GET");
    expect(gets[0]![0]).not.toBe(gets[1]![0]);
  });
});
