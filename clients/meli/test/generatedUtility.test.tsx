import { act, cleanup, render, waitFor } from "@testing-library/react";
import { webcrypto } from "node:crypto";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { GeneratedUtility, type UtilityItem } from "../src/GeneratedUtility";
import type { CanvasView } from "../src/Canvas";
import { InputHint } from "../src/problems";
import { api } from "../src/data";
import { Result } from "../src/Result";
import { Settings, workspaceDestinations } from "../src/Settings";
import { AppPicker } from "../src/AppPicker";
import { directorySearch } from "../src/catalog";
import { Journey } from "../src/navigation";
import { contentOf, sceneKey, shapeHash, type Scene } from "../src/scene";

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
async function confirmed(text: string) {
  await act(async () => surface.command!.submit(text));
  await act(async () => surface.deck!.controls.find(a => a.label === "Generate layout")!.invoke());
}
function layout() {
  return (
    surface.deck?.choices.layout ??
    surface.entries!.find((e) => e.choices)?.choices!.layout
  );
}
const generatedReply = "I switched the items to a summary so you can scan them together.";
function scenes() {
  const current = new Map<string, Scene>();
  const rejected = new Map<string, Scene[]>();
  const liked = new Map<string, Scene[]>();
  const starred = new Map<string, Scene>();
  const design = vi.fn(async (scene: Scene): Promise<Scene> => ({
    ...scene,
    parts: [
      {
        type: scene.parts?.[0]?.type === "records" ? "summary" : "records",
        fields: scene.fields,
      },
    ],
  }));
  const request = vi.fn(
    async (path: string, method = "GET", body?: unknown) => {
      const pref = body as { scene: Scene; action?: string; reason?: string; instruction?: string };
      if (path.endsWith("/usage")) return {};
      if (path.endsWith("/preview")) return { instruction: pref.instruction, eligible: true, reply: "" };
      const key = path.replace(/\/(feedback|regenerate)$/, "");
      const state = () => ({
          scene:
            starred.get(key) ?? liked.get(key)?.[0] ?? current.get(key) ?? null,
          rejected: rejected.get(key) ?? [],
          liked: liked.get(key) ?? [],
          default: starred.get(key) ?? null,
        });
      if (method === "GET") return state();
      if (path.endsWith("/regenerate")) {
        const next = await design(pref.scene);
        current.set(key, next);
        return { scene: next, reply: generatedReply };
      }
      if (method === "PUT") {
        current.set(key, pref.scene);
        if (!starred.has(key)) starred.set(key, pref.scene);
      }
      if (method === "POST") {
        const others = (s: Scene) => sceneKey(s) !== sceneKey(pref.scene);
        if (pref.action === "like")
          liked.set(key, [
            pref.scene,
            ...(liked.get(key) ?? []).filter(others),
          ]);
        if (pref.action === "default") starred.set(key, pref.scene);
        if (pref.action === "dislike") {
          liked.set(key, (liked.get(key) ?? []).filter(others));
          rejected.set(key, [
            pref.scene,
            ...(rejected.get(key) ?? []).filter(others),
          ]);
        }
      }
      return state();
    },
  );
  return { request, current, rejected, liked, starred, design };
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
  it("describes the available Settings sections before generation and after filtering or a change of access", async () => {
    const {request, design} = scenes();
    const go = vi.fn();
    const ui = (search = "", workspace = true) => (
      <Settings accessKey={workspace ? "all-settings" : "appearance-only"} view={view}
        request={request} receiptId="settings" dismiss={vi.fn()} register={vi.fn()}
        workspace={workspace ? {tools:[], select:vi.fn()} : undefined}
        search={directorySearch({type:"settings", search}, go, workspaceDestinations)} />
    );
    const mounted = render(ui());
    await waitFor(() => expect(surface.feedbackActions?.[0]?.disabled).toBe(false));
    expect(surface.subtitle).toBe("Manage settings for Meli.");
    expect(surface.deck!.description).toBe("Appearance preferences and workspace configuration.");
    mounted.rerender(ui("Dark"));
    expect(choices().map(option => option.title)).toEqual(["Dark"]);
    expect(surface.deck!.description).toBe("Appearance preferences for this device.");
    mounted.rerender(ui("Workspace"));
    expect(choices().map(option => option.title)).toEqual(["Workspace settings"]);
    expect(surface.deck!.description).toBe("Configuration for your workspace.");
    mounted.rerender(ui("", false));
    expect(choices().some(option => option.title === "Workspace settings")).toBe(false);
    expect(surface.deck!.description).toBe("Appearance preferences for this device.");
    mounted.rerender(ui("No matching preference"));
    expect(choices()).toEqual([]);
    expect(surface.deck!.description).toBeUndefined();
    expect(design).not.toHaveBeenCalled();
  });
  it("leaves clean Settings immediately and reviews only outstanding edits before discarding", async () => {
    const {request, design} = scenes();
    const dismiss = vi.fn();
    const position: NonNullable<CanvasView["position"]> = {};
    localStorage.removeItem("contour.appearance");
    render(<Settings accessKey="account" view={{...view, position}} request={request} receiptId="settings"
      dismiss={dismiss} register={vi.fn()} search={directorySearch({type:"settings"}, vi.fn())} />);
    await waitFor(() => expect(surface.feedbackActions?.[0]?.disabled).toBe(false));
    const control = (label: string) => surface.deck!.controls.find(action => action.label === label)!;
    const choose = (id: string) => act(() => choices().find(choice => choice.id === id)!.action!());
    const firstBack = control("Back");
    expect(control("Save").disabled).toBe(true);
    act(() => control("Save").invoke());
    expect(dismiss).not.toHaveBeenCalled();
    act(() => firstBack.invoke());
    expect(dismiss).toHaveBeenCalledWith(false);
    dismiss.mockClear();

    choose("light");
    act(() => firstBack.invoke());
    expect(dismiss).not.toHaveBeenCalled();
    expect(control("Save").disabled).toBe(false);
    choose("system");
    expect(position.appearanceDraft).toBeUndefined();
    expect(control("Back")).toBeDefined();
    expect(control("Save").disabled).toBe(true);
    choose("dark");
    act(() => control("Cancel").invoke());
    expect(surface.deck!.controls.map(action => action.label)).toEqual(["Discard changes", "Keep editing", "Save changes"]);
    expect(surface.deck!.conversation?.messages?.at(-1)).toMatchObject({
      speaker: "Meli", text: "You have unsaved changes.\n\nAppearance would change from Follow device to Dark.",
    });
    expect(dismiss).not.toHaveBeenCalled();
    const staleDiscard = control("Discard changes");
    act(() => control("Keep editing").invoke());
    expect(surface.deck!.conversation).toBeUndefined();
    expect(choices().find(choice => choice.id === "dark")?.selected).toBe(true);
    act(() => staleDiscard.invoke());
    expect(dismiss).not.toHaveBeenCalled();
    choose("light");
    act(() => control("Cancel").invoke());
    expect(surface.deck!.conversation?.messages?.at(-1)?.text).toContain("Appearance would change from Follow device to Light.");
    act(() => control("Discard changes").invoke());
    expect(dismiss.mock.calls).toEqual([[false]]);
    expect(position.appearanceDraft).toBeUndefined();
    expect(localStorage.getItem("contour.appearance")).toBeNull();
    expect(design).not.toHaveBeenCalled();
    expect(request.mock.calls.filter(([path]) => /preview|regenerate/.test(path))).toEqual([]);
  });
  it("saves the reviewed appearance directly with the editor's existing save behavior", async () => {
    const {request, design} = scenes();
    const dismiss = vi.fn(), position: NonNullable<CanvasView["position"]> = {};
    localStorage.setItem("contour.appearance", "light");
    render(<Settings accessKey="account" view={{...view, position}} request={request} receiptId="settings"
      dismiss={dismiss} register={vi.fn()} search={directorySearch({type:"settings"}, vi.fn())} />);
    await waitFor(() => expect(surface.feedbackActions?.[0]?.disabled).toBe(false));
    const control = (label: string) => surface.deck!.controls.find(action => action.label === label)!;
    act(() => choices().find(choice => choice.id === "system")!.action!());
    act(() => control("Cancel").invoke());
    expect(surface.deck!.conversation?.announcement).toContain("Appearance would change from Light to Follow device.");
    expect(localStorage.getItem("contour.appearance")).toBe("light");
    act(() => control("Save changes").invoke());
    expect(dismiss).toHaveBeenCalledExactlyOnceWith(true);
    expect(position.appearanceDraft).toBeUndefined();
    expect(localStorage.getItem("contour.appearance")).toBeNull();
    expect(design).not.toHaveBeenCalled();
  });
  it("opens the staged app directly when its review is saved", async () => {
    const {request, design} = scenes();
    const save = vi.fn(), cancel = vi.fn(), position: NonNullable<CanvasView["position"]> = {};
    render(<AppPicker accessKey="account" view={{...view, position}} request={request} receiptId="apps"
      apps={new Map([["fleet", "Fleet"]])} tools={[]} save={save} cancel={cancel} register={vi.fn()}
      directory={{ ids:["fleet"], start:0, sourceKey:"", selectStart:vi.fn() }} />);
    await waitFor(() => expect(surface.feedbackActions?.[0]?.disabled).toBe(false));
    const control = (label: string) => surface.deck!.controls.find(action => action.label === label)!;
    act(() => choices().find(choice => choice.id === "fleet")!.action!());
    act(() => control("Cancel").invoke());
    expect(surface.deck!.conversation?.announcement).toContain("App selection would change from None to Fleet.");
    expect(save).not.toHaveBeenCalled();
    act(() => control("Save changes").invoke());
    expect(save).toHaveBeenCalledExactlyOnceWith("fleet");
    expect(cancel).not.toHaveBeenCalled();
    expect(position.appSelection).toBeUndefined();
    expect(design).not.toHaveBeenCalled();
  });
  it("reviews the complete draft from an empty filtered editor, then invalidates an outdated confirmation", () => {
    const {request} = scenes(), close = vi.fn(), position = {};
    const ui = (changes: string[]) => <GeneratedUtility scope="empty-editor" view={{...view, position}}
      request={request} items={[]} schema={schema} controls={{draft:{changes, close}}} />;
    const changes = ["Appearance would change from Light to Dark.", "Start view would change from Day to Week."];
    const mounted = render(ui(changes));
    const action = (label: string) => surface.deck!.controls.find(control => control.label === label)!;
    act(() => action("Cancel").invoke());
    const message = surface.deck!.conversation?.messages?.at(-1)?.text;
    for (const change of changes) expect(message).toContain(change);
    const discard = action("Discard changes");
    mounted.rerender(ui(changes.slice(0, 1)));
    act(() => discard.invoke());
    expect(close).not.toHaveBeenCalled();
    expect(surface.deck!.conversation).toBeUndefined();
    act(() => action("Cancel").invoke());
    expect(surface.deck!.conversation?.messages?.at(-1)?.text).not.toContain("Start view");
    act(() => action("Discard changes").invoke());
    expect(close).toHaveBeenCalledExactlyOnceWith(false);
    expect(request).not.toHaveBeenCalled();
  });
  it("keeps explicitly ordered operation sections in read-first order, even when more plans exist", async () => {
    const { request } = scenes();
    const options = [
      { id: "read", data: { name: "Your connections", category: "Read from cluster" } },
      { id: "add", data: { name: "Add a connection", category: "Plan with agent" } },
      { id: "change", data: { name: "Change a connection", category: "Plan with agent" } },
    ];
    render(<GeneratedUtility scope="settings" sectionField="category" items={options}
      request={request} view={view} schema={schema} />);
    await waitFor(() => expect(surface.feedbackActions?.[0]?.disabled).toBe(false));
    expect(choices().map((c) => c.id)).toEqual(["read", "add", "change"]);
  });
  it("honors a concurrent first registration and keeps its default independent of Likes on reopen", async () => {
    let winner: Scene | null = null;
    const request = vi.fn(async (_path: string, method = "GET", raw?: unknown) => {
      if (method === "PUT") {
        const { scene } = raw as { scene: Scene };
        winner = { ...scene, parts: [{ type: "records", fields: scene.fields }] };
      }
      return { scene: winner, default: winner, liked: [], rejected: [] };
    });
    const ui = <GeneratedUtility scope="apps" items={items()} schema={schema} view={view} request={request} />;
    const bookmark = () => surface.feedbackActions!.find(a => a.glyph === "bookmark")!;
    const like = () => surface.feedbackActions!.find(a => a.glyph === "like")!;
    const first = render(ui);
    await waitFor(() => expect(bookmark().pressed).toBe(true));
    expect(like().pressed).toBe(false);
    act(() => bookmark().invoke());
    expect(bookmark().pressed).toBe(true);
    first.unmount();
    render(ui);
    await waitFor(() => expect(bookmark().pressed).toBe(true));
    expect(like().pressed).toBe(false);
    expect(layout()).toBe("stack");
    expect(request.mock.calls.filter(([, method]) => method === "PUT")).toHaveLength(1);
    expect(request.mock.calls.some(([, method]) => method === "POST")).toBe(false);
  });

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
    expect(request.mock.calls.filter(([path]) => !path.endsWith("/usage")).map(([, m]) => m)).toEqual(["GET", "GET", "PUT"]);
    const usage = request.mock.calls.filter(([path]) => path.endsWith("/usage")).map(([, , body]) => body);
    expect(usage).toEqual(["page","select","select"].map(action => ({action, presentation:"summary", eventId:expect.any(String)})));
    const writes = JSON.stringify(request.mock.calls);
    expect(writes).not.toMatch(
      /Same label|Operators|Developers|test-receipt|Unavailable/,
    );
  });
  it("rebinds a saved segmented scene to current options, descriptions and separate authorized actions", async () => {
    const { request, current, design } = scenes();
    const options: UtilityItem[] = [
      {
        id: "system",
        data: {
          name: "Device",
          description: "Use this device.",
          category: "Appearance",
        },
        icon: "device",
        selected: true,
        open: vi.fn(),
      },
      {
        id: "light",
        data: {
          name: "Light",
          description: "Use light ink.",
          category: "Appearance",
        },
        icon: "sun",
        selected: false,
        open: vi.fn(),
      },
      {
        id: "open",
        data: {
          name: "Workspace",
          description: "Open workspace settings.",
          category: "Workspace",
        },
        open: vi.fn(),
      },
    ];
    const shape = contentOf(
      options.map((o) => o.data),
      schema,
    );
    const key =
      "/meli/scenes/" +
      (await shapeHash("utility/settings/deck", schema, shape));
    current.set(key, {
      version: 1,
      kind: "collection",
      accent: "fern",
      fields: ["name"],
      parts: [{ type: "segmented", fields: ["name"] }],
    });
    const settings = (items: UtilityItem[]) => (
      <GeneratedUtility
        scope="settings"
        items={items}
        exclusiveGroup="Appearance"
        sectionField="category"
        view={view}
        request={request}
        schema={schema}
      />
    );
    const mounted = render(settings(options));
    await waitFor(() =>
      expect(surface.feedbackActions![0]!.disabled).toBe(false),
    );
    expect(layout()).toBe("segmented");
    expect(choices()[0]).toMatchObject({
      icon: "device",
      exclusiveGroup: "Appearance",
      detail: "Use this device.",
    });
    expect(choices()[2]!.exclusiveGroup).toBeUndefined();
    const former = choices()[2]!.action!;
    mounted.rerender(settings([options[1]!]));
    expect(layout()).toBe("stack");
    act(() => former());
    expect(options[2]!.open).not.toHaveBeenCalled();
    mounted.rerender(settings(options));
    expect(layout()).toBe("segmented");
    expect(request.mock.calls.every(([, method]) => method === "GET")).toBe(
      true,
    );
    expect(design).not.toHaveBeenCalled();
  });
  it("regenerates the style of an existing control in place and keeps its default and live destinations", async () => {
    const {request, design, starred} = scenes();
    const ordinary = vi.fn();
    const options: UtilityItem[] = [
      {id:"device", data:{name:"Follow device", category:"Appearance"}, selected:true, icon:"device", open:vi.fn()},
      {id:"light", data:{name:"Light", category:"Appearance"}, selected:false, icon:"sun", open:vi.fn()},
      {id:"workspace", data:{name:"Workspace settings", category:"Workspace"}, open:vi.fn()},
    ];
    design.mockImplementationOnce(async (scene) => ({...scene, layout:{...scene.layout, choiceIcons:"only"}}));
    render(<GeneratedUtility scope="settings" items={options} exclusiveGroup="Appearance" sectionField="category"
      request={request} schema={schema} view={{...view, ask:ordinary}} />);
    await waitFor(() => expect(surface.feedbackActions![0]!.disabled).toBe(false));
    const original = [...starred.values()][0]!;
    expect(layout()).toBe("segmented");
    await act(async () => surface.ask!("Show my connections"));
    expect(ordinary).toHaveBeenCalledOnce();
    await act(async () => surface.ask!("Use icon-only buttons"));
    const preview = request.mock.calls.find(([path]) => path.endsWith("/preview"))?.[2];
    expect(preview).toMatchObject({context:{segmented:true, selectable:true, choiceIcons:true, iconOnlySegments:true}});
    expect(design).not.toHaveBeenCalled();
    await act(async () => surface.deck!.controls.find(a => a.label === "Generate layout")!.invoke());
    expect(design).toHaveBeenCalledOnce();
    expect(layout()).toBe("segmented");
    expect(surface.deck!.choices.choiceIcons).toBe("only");
    expect(surface.deck!.trail!.groups).toHaveLength(2);
    expect(surface.deck!.trail!.active).toBe(0);
    expect(choices()[0]).toMatchObject({title:"Follow device", selected:true, icon:"device"});
    expect(choices()[2]!.selected).toBeUndefined();
    act(() => choices()[2]!.action!());
    expect(options[2]!.open).toHaveBeenCalledOnce();
    expect(surface.layoutVersions).toHaveLength(2);
    expect(surface.layoutVersions?.find(v => v.selected)?.id).not.toBe(sceneKey(original));
    expect([...starred.values()]).toEqual([original]);
  });
  it("keeps the original layout reachable while its replacement saves and finishes in the background", async () => {
    const saved = scenes();
    let release!: () => void;
    const writing = new Promise<void>((done) => {
      release = done;
    });
    const request = vi.fn(
      async (path: string, method = "GET", body?: unknown) => {
        if (path.endsWith("/regenerate")) await writing;
        return saved.request(path, method, body);
      },
    );
    const props = {
      scope: "settings",
      items: items(),
      schema,
      view: { ...view, heading: "Settings" },
      description: "Appearance preferences for this device.",
    };
    render(<GeneratedUtility {...props} request={request} />);
    await waitFor(() =>
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")?.disabled).toBe(false),
    );
    const original = layout();
    expect(surface.deck!.description).toBe(props.description);
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    const note = "Just select a different view for Settings please";
    let completion: unknown;
    await act(async () => surface.command!.submit(note));
    const preview = request.mock.calls.find(([path]) => path.endsWith("/preview"))?.[2] as {eventId:string};
    expect(preview.eventId).toEqual(expect.any(String));
    expect(surface.deck!.conversation).toEqual({ request: note, reply: "" });
    expect(surface.deck!.description).toBeUndefined();
    expect(surface.deck!.trail!.groups).toHaveLength(2);
    expect(request.mock.calls.filter(([p]) => p.endsWith("/regenerate"))).toHaveLength(0);
    const confirm = surface.deck!.controls.find(a => a.label === "Generate layout")!;
    act(() => { completion = confirm.invoke(); confirm.invoke(); });
    const turn = surface.deck!.trail!;
    expect(surface.command).toBeUndefined();
    expect(surface.deck!.notice).toBeUndefined();
    expect(surface.deck!.progress).toMatchObject({ state: "loading" });
    expect(surface.deck!.description).toBeUndefined();
    expect(turn.active).toBe(1);
    expect(request.mock.calls.filter(([p]) => p.endsWith("/regenerate"))).toHaveLength(1);
    act(() => turn.groups[0]!.open());
    expect(surface.deck!.trail!.active).toBe(0);
    expect(surface.deck!.progress).toBeUndefined();
    expect(layout()).toBe(original);
    await act(async () => {
      release();
      await completion;
    });
    expect(surface.deck!.trail!.active).toBe(0);
    expect(layout()).not.toBe(original);
    act(() => surface.deck!.trail!.groups[1]!.open());
    expect(surface.deck!.conversation).toEqual({request:note, reply:generatedReply});
    expect(surface.deck!.description).toBeUndefined();
    expect(surface.deck!.controls.some(action => action.label === "Generate layout")).toBe(false);
    act(() => surface.deck!.trail!.groups[0]!.open());
    expect(surface.deck!.progress).toBeUndefined();
    expect(surface.deck!.trail!.groups).toHaveLength(2);
    expect(layout()).not.toBe(original);
    expect(surface.deck!.notice).toBeUndefined();
    expect(surface.deck!.description).toBe(props.description);
    expect(surface.message).toBeUndefined();
    expect(
      saved.request.mock.calls.filter(([path]) =>
        path.endsWith("/regenerate"),
      )[0]?.[2],
    ).toMatchObject({
      provider: "kimi-code", confirmed: true,
      instruction: note,
      requestId: preview.eventId,
    });
  });

  it("keeps repeated regenerations on one source and restores prior-day layouts locally", async () => {
    const fields = ["name", "category"];
    const original: Scene = {version:1, kind:"collection", accent:"fern", fields, parts:[{type:"records",fields}]};
    const prior: Scene = {...original, layout:{rowDensity:"compact"}};
    const grid: Scene = {...original, parts:[{type:"summary",fields}]};
    const spaced: Scene = {...original, layout:{sectionGap:"wide"}};
    let generations = 0;
    const request = vi.fn(async (path:string, _method?:string, body?:unknown) => {
      if (path.endsWith("/preview"))
        return {instruction:(body as {instruction:string}).instruction, eligible:true, reply:""};
      if (path.endsWith("/regenerate")) {
        generations++;
        return generations === 1 ? {scene:grid, reply:"I arranged the choices in a grid."}
          : {scene:spaced, reply:"I gave the sections more space."};
      }
      if (path.includes("/session-layouts?")) return [];
      return {scene:original, default:original, versions:[original, prior]};
    });
    render(<GeneratedUtility scope="settings" directoryGoal="work" items={items()} schema={schema} request={request}
      view={view} pagination={{noun:"Settings", start:0, selectStart:vi.fn(), sourceKey:"search-0"}} />);
    const versions = () => surface.layoutVersions!;
    await waitFor(() => expect(versions()).toHaveLength(2));
    const older = versions()[1]!;
    expect(older).toMatchObject({label:"List", detail:"Compact rows"});
    const root = surface.deck!.trail!.groups[0]!.id;
    for (const [i, note] of ["Use a grid", "More space between sections"].entries()) {
      act(() => surface.feedbackActions!.find(a => a.glyph === "regenerate")!.invoke());
      await act(async () => surface.command!.submit(note));
      expect(surface.deck!.trail!.groups).toHaveLength(i + 2);
      act(() => older.select());
      expect(surface.deck!.conversation?.request).toBe(note);
      await act(async () => surface.deck!.controls.find(a => a.label === "Generate layout")!.invoke());
      const rail = surface.deck!.trail!;
      expect(rail.groups[rail.active]!.id).toBe(root);
      expect(rail.groups).toHaveLength(i + 2);
      expect(versions()).toHaveLength(i + 3);
    }
    const before = request.mock.calls.length;
    act(() => versions().find(v => v.id === older.id)!.select());
    expect(versions().find(v => v.selected)?.id).toBe(older.id);
    expect(surface.feedbackActions!.find(a => a.glyph === "bookmark")?.pressed).toBe(false);
    expect(surface.deck!.trail!.groups).toHaveLength(3);
    expect(surface.deck!.trail!.active).toBe(0);
    expect(request.mock.calls).toHaveLength(before);
    expect(generations).toBe(2);
  });

  it.each([undefined, 409, 503, 410])(
    "keeps a failed revision and safely retries its request (%s)",
    async (status) => {
      const saved = scenes();
      let fail = true;
      const ids: string[] = [];
      const request = async (path: string, method = "GET", body?: unknown) => {
        if (path.endsWith("/regenerate")) {
          ids.push((body as { requestId: string }).requestId);
          if (fail)
            throw Object.assign(new TypeError("unavailable"), { status });
        }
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
        expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")?.disabled).toBe(false),
      );
      act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
      await confirmed("use a vertical list");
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
      expect(ids).toHaveLength(2);
      expect(ids[0] === ids[1]).toBe(status !== 410);
      expect(surface.deck!.trail!.groups).toHaveLength(2);
    },
  );

  it("completes a layout for one search without replacing a different search the user returned to", async () => {
    const saved = scenes();
    let done!: () => void;
    const writing = new Promise<void>((resolve) => {
      done = resolve;
    });
    const request = async (path: string, method = "GET", body?: unknown) => {
      if (path.endsWith("/regenerate")) await writing;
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
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")?.disabled).toBe(false),
    );
    const original = layout();
    rerender(ui(1));
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    let completion: unknown;
    await act(async () => surface.command!.submit("use a list"));
    act(() => { completion = surface.deck!.controls.find(a => a.label === "Generate layout")!.invoke(); });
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
    expect(surface.deck!.trail!.active).toBe(1);
  });

  it("finishes a revision in its originating shape and restores it after returning from an operation", async () => {
    const saved = scenes();
    let finish!: () => void;
    const gate = new Promise<void>((resolve) => { finish = resolve; });
    const request = async (path: string, method = "GET", body?: unknown, signal?: AbortSignal) => {
      if (path.endsWith("/regenerate")) {
        await gate;
        expect(signal!.aborted).toBe(false);
      }
      return saved.request(path, method, body);
    };
    const position = {};
    const groups = ["Settings", "Workspace settings"].map((label, index) => ({
      id: "group-" + index, label, start: 0, open: vi.fn(),
    }));
    const ui = (active: number) => (
      <GeneratedUtility scope="settings" items={items()} request={request} view={{ ...view, position }}
        schema={active ? { ...schema, title: "Workspace operations" } : schema}
        pagination={{ noun: groups[active]!.label, start: 0, selectStart: vi.fn(),
          sourceKey: groups[active]!.id, trail: { groups, active, authorityKey: "allowed" } }}
      />
    );
    const mounted = render(ui(0));
    const regenerate = () => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!;
    await waitFor(() => expect(regenerate().disabled).toBe(false));
    act(() => regenerate().invoke());
    let completion: unknown;
    await act(async () => surface.command!.submit("A different view please"));
    act(() => { completion = surface.deck!.controls.find(a => a.label === "Generate layout")!.invoke(); });
    mounted.rerender(ui(1));
    expect(surface.deck!.progress).toBeUndefined();
    await act(async () => { finish(); await completion; });
    expect(layout()).toBe("grid");
    expect(surface.deck!.trail!.groups[surface.deck!.trail!.active]!.id).toBe("group-1");
    mounted.unmount();
    const returned = render(ui(1));
    returned.rerender(ui(0));
    await waitFor(() => expect(regenerate().disabled).toBe(false));
    expect(layout()).toBe("stack");
    const rail = surface.deck!.trail!;
    expect(rail.groups[rail.active]!.id).toBe("group-0");
    expect(saved.design).toHaveBeenCalledOnce();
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
        controls={{save:{label:"Save",invoke:vi.fn()}}}
        batches={[
          { title: "First batch", anchor: "first", ids: ["one", "two"] },
        ]}
      />,
    );
    await waitFor(() =>
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")?.disabled).toBe(false),
    );
    expect(surface.deck).toBeUndefined();
    expect(surface.entries?.at(-1)?.controls?.actions[0]?.label).toBe("Save");
    expect(surface.entries?.at(-1)?.gapBefore).toBeGreaterThanOrEqual(24);
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    await confirmed("use a list");
    const deck = surface.deck!;
    expect(deck.trail!.groups).toHaveLength(2);
    expect(deck.sections?.[0]).toMatchObject({
      noun: "First batch",
      choices: { layout: "stack" },
    });
    act(() => surface.layoutVersions!.find(v => !v.selected)!.select());
    expect(surface.deck!.sections?.[0]).toMatchObject({
      noun: "First batch",
      choices: { layout: "grid" },
    });
  });

  it("switches defaults without casting a vote and preserves explicit feedback", async () => {
    const { request, design } = scenes();
    const props = { scope: "settings", items: items(), request, schema, view };
    const first = render(<GeneratedUtility {...props} />);
    const button = (glyph: string) => surface.feedbackActions!.find(a => a.glyph === glyph)!;
    await waitFor(() => expect(button("bookmark").pressed).toBe(true));
    expect(button("like").pressed).toBe(false);
    const original = layout();
    act(() => button("like").invoke());
    const reason = "I like seeing my theme choices side by side";
    await act(async () => surface.command!.submit(reason));
    expect(request.mock.calls.filter(([path]) => path.endsWith("/feedback")).at(-1)?.[2]).toMatchObject({ action: "like", reason });
    act(() => button("regenerate").invoke());
    await confirmed("just come up with something different");
    expect(layout()).not.toBe(original);
    expect(button("bookmark").pressed).toBe(false);
    await act(async () => button("bookmark").invoke());
    expect(button("bookmark").pressed).toBe(true);
    expect(button("like").pressed).toBe(false);
    act(() => button("dislike").invoke());
    await act(async () => surface.command!.submit("the grouping feels cramped to me"));
    expect(button("bookmark").pressed).toBe(true);
    first.unmount();
    render(<GeneratedUtility {...props} />);
    await waitFor(() => expect(button("bookmark").pressed).toBe(true));
    expect(button("dislike").pressed).toBe(true);
    expect(button("like").pressed).toBe(false);
    expect(layout()).not.toBe(original);
    expect(design).toHaveBeenCalledOnce();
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
      ["Set as default", true],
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
    expect(surface.feedbackActions).toHaveLength(4);
    expect(surface.feedbackActions!.every((a) => a.disabled)).toBe(true);
    expect(choices()).toEqual([]);
  });
  it("uses one choice deck, honors measured offsets for semantic input, and preserves live controls without creating receipt sections", async () => {
    const { request, design } = scenes(),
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
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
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
    design.mockRejectedValueOnce(
      Object.assign(new InputHint("Work controls stay below the choices."), {
        status: 422,
      }),
    );
    design.mockImplementationOnce(async (s) => ({
      ...s,
      parts: [{ type: "records", fields: s.fields }],
      layout: { ...s.layout, pageSize: 3, rowDividers: "line" },
    }));
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    await confirmed("put actions above the choices");
    expect(surface.deck?.progress?.message).toMatch(/below the choices/);
    expect(surface.deck?.notice).toBeUndefined();
    act(() =>
      surface
        .deck!.controls.find((a) => a.label === "Revise request")!
        .invoke(),
    );
    await confirmed("show 3 per page and show dividers");
    expect(surface.deck?.limit).toBe(3);
    expect(surface.deck?.choices).toMatchObject({
      layout: "stack",
      dividers: "line",
    });
    expect(
      surface.deck?.choices.items.find((c) => c.id === "opt-7")?.selected,
    ).toBe(true);
    expect(surface.context).toBe("neutral");
    const post = request.mock.calls.filter(([, m]) => m === "POST").at(-1)?.[2];
    expect(post).toMatchObject({
      instruction: "show 3 per page and show dividers",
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
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    const original = surface.deck!.fitKey;
    expect(original).toBeTruthy();
    rerender(ui(rows.slice(0, 1), "one", 2));
    expect(surface.deck!.fitKey).toBe(original);
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    await confirmed("use a vertical list and compact rows");
    const revised = surface.deck!.fitKey;
    expect(revised).toBeTruthy();
    expect(revised).not.toBe(original);
    await act(async () => surface.feedbackActions!.find(a => a.glyph === "bookmark")!.invoke());
    rerender(ui([], "no matches"));
    expect(surface.deck!.fitKey).toBe(revised);
    expect(surface.deck!.choices.items).toEqual([]);
    rerender(ui(rows, ""));
    expect(surface.deck!.fitKey).toBe(revised);
    await waitFor(() =>
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    expect(surface.deck!.fitKey).toBe(revised);
    unmount();
    render(ui(rows, ""));
    await waitFor(() =>
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    expect(surface.deck!.fitKey).toBe(revised);
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    await confirmed("show 4 per page");
    expect(surface.deck!.fitKey).not.toBe(revised);
  });
  it("ignores a previous search's measurements until the current fit arrives and keeps a visible staged choice during reflow", async () => {
    const { request, design } = scenes(),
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
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    surface.deck!.onPages!([0, 14, 26, 40], 0);
    rerender(ui("new"));
    expect(register.mock.calls.at(-1)![0]!("next")).toBe(false);
    surface.deck!.onPages!([0, 12, 24, 36, 48], 0);
    expect(register.mock.calls.at(-1)![0]!("next")).toBe(true);
    expect(selectStart).toHaveBeenLastCalledWith(12);
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    design.mockImplementationOnce(async (s) => ({
      ...s,
      layout: { ...s.layout, pageSize: 3 },
    }));
    await confirmed("3 apps per page");
    expect(selectStart).toHaveBeenLastCalledWith(9, {});
  });
  it("reuses a legacy visual while allowing measured capacity and preserves an explicitly saved six on remount", async () => {
    const { request, current, design } = scenes(),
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
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    expect(surface.deck?.limit).toBeUndefined();
    expect(surface.deck?.choices).toMatchObject({
      layout: "stack",
      density: "compact",
      dividers: "line",
    });
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    design.mockImplementationOnce(async (s) => ({
      ...s,
      layout: { ...s.layout, pageSize: 6 },
    }));
    await confirmed("show 6 per page");
    expect(surface.deck?.limit).toBe(6);
    expect(current.get(oldKey)).toEqual(old);
    await act(async () => surface.feedbackActions!.find(a => a.glyph === "bookmark")!.invoke());
    unmount();
    render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    expect(surface.deck?.limit).toBe(6);
    expect(surface.deck?.choices.dividers).toBe("line");
  });
  it("keeps legacy exclusions after registering and reopening a deck, while honoring a newer selected layout", async () => {
    const { request, current, rejected, starred } = scenes(),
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
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    expect(current.has(active)).toBe(true);
    first.unmount();
    const second = render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.disabled).toBe(false),
    );
    act(() => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
    await confirmed("use a list");
    expect(surface.deck?.progress?.message).toMatch(/doesn’t fit this view/);
    expect(request.mock.calls.some(([, method]) => method === "POST")).toBe(
      true,
    );
    second.unmount();
    // A genuine later selection in the new scope takes precedence.
    starred.set(active, { ...declined, layout: {} });
    render(ui);
    await waitFor(() =>
      expect(surface.feedbackActions![0]!.disabled).toBe(false),
    );
    expect(surface.deck?.choices.layout).toBe("stack");
    act(() => surface.feedbackActions!.find((a) => a.glyph === "like")!.invoke());
    await act(async () => surface.command!.submit("list"));
    expect(surface.feedbackActions!.find((a) => a.glyph === "like")?.pressed).toBe(true);
    expect(
      request.mock.calls.filter(([path, method]) => method === "POST" && !path.endsWith("/preview") && !path.endsWith("/usage")),
    ).toHaveLength(2);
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
    expect(surface.command).toMatchObject({label:find.label, purpose:find.purpose, cancel:find.cancel});
    expect(surface.feedbackHeading).toMatchObject({ label: "Services", detail: "2 total" });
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

it("shares a quota receipt across Settings, Apps and results, then retries the original ID only on request", async () => {
  const saves = scenes(), attempts: string[] = [];
  const serverTime = "2026-12-03T23:56:00.000Z", retryAt = "2026-12-04T00:00:00.000Z";
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({
    code: "daily_layout_limit", message: "Daily limit reached.",
    recovery: { kind: "retryAfter", serverTime, retryAt },
  }), { status: 429 })));
  const remote = api({ bearer: async () => "test", refresh: async () => null });
  let localTime = Date.parse("2032-06-01T09:00:00Z");
  const clock = vi.spyOn(Date, "now").mockImplementation(() => localTime);
  const request = (path: string, method = "GET", body?: unknown) => {
    if (path.endsWith("/regenerate")) {
      attempts.push((body as { requestId: string }).requestId);
      if (attempts.length === 1) return remote(path, method, body);
    }
    return saves.request(path, method, body);
  };
  const ui = (scope: string) => <GeneratedUtility scope={scope} view={view} schema={schema}
    items={items()} request={request} />;
  const ask = async () => {
    const action = () => surface.feedbackActions!.find((a) => a.glyph === "regenerate")!;
    await waitFor(() => expect(action().disabled).toBe(false));
    act(() => action().invoke());
    await confirmed("Another view please");
    expect(surface.deck!.controls.map((a) => a.label)).toEqual(["Try again"]);
    const retry = surface.deck!.controls[0]!;
    expect(retry).toMatchObject({ disabled: true, detailLabel: "4m 00s" });
    act(() => retry.invoke());
    expect(attempts).toHaveLength(1);
  };
  try {
    const settings = render(ui("settings"));
    await ask();
    const original = surface.deck!.progress!.id;
    const apps = render(ui("apps"));
    await ask();
    apps.unmount();
    const rows = render(<Result place={{ type: "result", app: "directory", tool: "records",
      path: "root", label: "Records", data: [{ name: "Record" }], schema }} request={request} view={view} open={vi.fn()} />);
    await ask();
    rows.unmount();
    settings.rerender(ui("settings"));
    expect(surface.deck!.progress!.id).toBe(original);
    localTime += 240000;
    act(() => window.dispatchEvent(new Event("pageshow")));
    expect(surface.deck!.controls[0]).toMatchObject({ label: "Try again", disabled: false });
    expect(surface.deck!.controls[0]!.detailLabel).toBeUndefined();
    expect(attempts).toHaveLength(1);
    act(() => surface.deck!.controls[0]!.invoke());
    await waitFor(() => expect(surface.deck!.progress).toBeUndefined());
    expect(attempts).toEqual([attempts[0], attempts[0]]);
  } finally {
    clock.mockRestore();
  }
});

it("reopens a daily directory on its default with previously generated versions available through layout history", async () => {
  const fields = ["name", "category"];
  const original: Scene = { version: 1, kind: "collection", accent: "fern", fields, parts: [{ type: "summary", fields }] };
  const chosen: Scene = { ...original, parts: [{ type: "records", fields }] };
  let currentDefault = chosen;
  const request = vi.fn(async (url: string, method = "GET") => url.includes("/session-layouts?")
    ? [{ id: "5188a88b-057f-48e9-85e6-49284ab672aa", previous: original, result: chosen }]
    : { default: currentDefault, scene: currentDefault });
  const journey = new Journey({ type: "time", path: [] });
  const settings = { type: "settings", goalId: "goal", start: 1 } as const;
  journey.push(settings);
  const open = () => <GeneratedUtility scope="settings" directoryGoal="goal" items={items()} request={request} schema={schema}
    view={{ ...view, position: journey.positions[journey.index] }} pagination={{ start: 1, noun: "Settings", selectStart: vi.fn(),
      trail: { active: 0, groups: [{ id: "search-0", label: "All settings", start: 0, open: vi.fn() }], authorityKey: "scope" },
    }} />;
  const app = render(open());
  await waitFor(() => expect(surface.layoutVersions).toHaveLength(2));
  expect(surface.deck!.trail!.groups).toHaveLength(1);
  expect(surface.deck!.choices.layout).toBe("stack");
  const old = surface.layoutVersions!.find(v => v.label === "Version 1")!;
  act(() => old.select());
  expect(surface.deck!.choices.layout).toBe("grid");
  journey.at(0);
  app.rerender(<></>);
  journey.at(1);
  app.rerender(open());
  const bookmark = () => surface.feedbackActions!.find(a => a.glyph === "bookmark")!;
  await waitFor(() => expect(bookmark().disabled).toBe(false));
  expect(bookmark().pressed).toBe(false);
  expect(surface.deck!.choices.layout).toBe("grid");

  function reenter() {
    journey.at(0);
    app.rerender(<></>);
    journey.push(settings);
    expect(journey.entries[journey.index]).toMatchObject({ start: 1 });
    app.rerender(open());
  }
  reenter();
  await waitFor(() => expect(bookmark().pressed).toBe(true));
  expect(surface.deck!.choices.layout).toBe("stack");
  expect(surface.layoutVersions!.some(v => v.id === old.id)).toBe(true);

  currentDefault = original;
  reenter();
  await waitFor(() => expect(bookmark().pressed).toBe(true));
  const rail = surface.deck!.trail!;
  expect(rail.groups[rail.active]!.id).toBe("search-0");
  expect(surface.layoutVersions!.find(v => v.selected)?.id).toBe(old.id);
  expect(surface.deck!.choices.layout).toBe("grid");
  currentDefault = { ...chosen, accent: "blue" };
  reenter();
  await waitFor(() => expect(bookmark().pressed).toBe(true));
  expect(surface.deck!.choices.layout).toBe("stack");
  expect(surface.deck!.trail!.groups.map(g => g.id)).toEqual(rail.groups.map(g => g.id));
  expect(request.mock.calls.every(([path, method = "GET"]) => method === "GET" || path.endsWith("/usage"))).toBe(true);
});

it("assesses typed layout requests before confirmation, keeps other Ask routing, and fails closed on denial or errors", async () => {
  const saved = scenes(), ordinary = vi.fn();
  const fallback = "Give this view a fresh, different layout that fits the same content.";
  const reply = "";
  let decision: "pending" | "allowed" | "denied" | "offline" | "malformed" = "pending";
  let release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  const request = vi.fn(async (path: string, method = "GET", body?: unknown) => {
    if (path.endsWith("/preview")) {
      const {instruction} = body as { instruction: string };
      if (decision === "pending") await gate;
      if (decision === "denied") return {instruction, eligible: false, reply: "Try a layout change, such as a list."};
      if (decision === "offline") throw new TypeError("offline");
      if (decision === "malformed") return {instruction, eligible: "true", reply};
      return {instruction, eligible: true, reply};
    }
    return saved.request(path, method, body);
  });
  render(<GeneratedUtility scope="settings" directoryGoal="work" items={items()} schema={schema}
    request={request} view={{...view, ask: ordinary}} pagination={{noun:"Settings", start:0, selectStart:vi.fn(),
      trail:{active:0, authorityKey:"work", groups:[{id:"search-0",label:"All settings",start:0,open:vi.fn()}]}}} />);
  const calls = (ending: string) => request.mock.calls.filter(([path]) => path.endsWith(ending));
  const action = (label: string) => surface.deck!.controls.find(a => a.label === label);
  act(() => surface.ask!("regenerate this view"));
  expect(ordinary).not.toHaveBeenCalled();
  expect(calls("/preview")).toHaveLength(0);
  await waitFor(() => expect(surface.feedbackActions!.some(a => !a.disabled)).toBe(true));
  act(() => surface.ask!("Summarize my last meeting"));
  expect(ordinary).toHaveBeenCalledWith("Summarize my last meeting");
  expect(calls("/usage").map(call => call[2])).toEqual([
    {action:"ask.explain",presentation:expect.any(String),eventId:expect.any(String)},
  ]);
  act(() => surface.feedbackActions!.find(a => a.glyph === "regenerate")!.invoke());
  expect(surface.command!.placeholder).toBe(fallback);
  let checking: unknown;
  act(() => { checking = surface.command!.submit("   "); });
  expect(surface.deck!.conversation?.request).toBe(fallback);
  expect(action("Generate layout")).toBeUndefined();
  expect(surface.deck!.progress).toBeUndefined();
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  await act(async () => { decision = "allowed"; release(); await checking; });
  expect(surface.deck!.conversation).toEqual({request:fallback, reply});
  const proposal = calls("/preview")[0]![2] as {directory:{id:string}};
  expect(proposal).toMatchObject({instruction:fallback, directory:{goal:"work", surface:"settings", group:"search-0", id:expect.any(String)}});
  const confirm = action("Generate layout")!;
  act(() => surface.deck!.trail!.groups[0]!.open());
  await act(async () => confirm.invoke());
  expect(calls("/regenerate")).toHaveLength(0);
  act(() => surface.deck!.trail!.groups[1]!.open(2));
  expect(surface.deck!.start).toBe(2);
  await act(async () => {
    const again = action("Generate layout")!;
    const started = again.invoke(); again.invoke(); await started;
  });
  expect(calls("/regenerate")).toHaveLength(1);
  expect(calls("/regenerate")[0]![2]).toMatchObject({confirmed:true, instruction:fallback, directory:proposal.directory});
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  act(() => surface.ask!("Show me a different view of last month's sales"));
  expect(ordinary).toHaveBeenCalledWith("Show me a different view of last month's sales");
  for (const [outcome, words] of [
    ["denied", "Please redesign this layout and send a message"],
    ["offline", "Regenerate this view as a grid"],
    ["malformed", "give me a different layout"],
  ] as const) {
    decision = outcome;
    await act(async () => surface.ask!(words));
    await waitFor(() => expect(action("Revise request")).toBeDefined());
    expect(ordinary).toHaveBeenCalledTimes(2);
    expect(action("Generate layout")).toBeUndefined();
    expect(!!action("Cancel")).toBe(decision === "denied");
    expect(surface.deck!.conversation?.request).toBe(words);
    if (decision === "denied") expect(surface.deck!.conversation?.reply).toBe("Try a layout change, such as a list.");
    else {
      expect(surface.deck!.conversation?.reply).toBe("");
      expect(surface.deck!.notice).toBeTruthy();
      expect(surface.deck!.notice).not.toBe("Checking layout request…");
    }
    act(() => action("Revise request")!.invoke());
    expect(surface.command!.initialValue).toBe(words);
    act(() => surface.command!.cancel());
  }
  expect(calls("/regenerate")).toHaveLength(1);
});

it("restores the verified replies, draft permissions, and completed conversations without fabricating legacy turns", async () => {
  const fields = ["name","category"];
  const original: Scene = { version:1, kind:"collection", accent:"fern", fields, parts:[{type:"summary",fields}] };
  const result: Scene = {...original, parts:[{type:"records",fields}]};
  const rows = [
    {id:"first", previous:original, instruction:"use cards", reply:"Ready to try cards.", eligible:true},
    {id:"second", previous:original, instruction:"order a pizza", reply:"I can help with this layout.", eligible:false},
    {id:"third", previous:original, result, instruction:"try a list", reply:"I arranged the settings as a list.", eligible:true},
    {id:"legacy", previous:original, result},
  ];
  const request = vi.fn(async (p: string) => p.includes("/session-layouts?") ? rows : {scene:original, default:original});
  render(<GeneratedUtility scope="settings" schema={schema} items={items()} directoryGoal="verified-work"
    request={request} view={{...view,position:{}}} pagination={{noun:"Settings",start:0,selectStart:vi.fn()}} />);
  await waitFor(() => expect(surface.deck!.trail!.groups).toHaveLength(4));
  const select = (index: number) => act(() => surface.deck!.trail!.groups[index]!.open());
  select(1);
  expect(surface.deck!.conversation).toEqual({request:"use cards",reply:""});
  expect(surface.deck!.controls.map(a=>a.label)).toEqual(["Cancel", "Generate layout"]);
  select(2);
  expect(surface.deck!.conversation).toEqual({request:"order a pizza",reply:"I can help with this layout."});
  expect(surface.deck!.controls.map(a=>a.label)).toEqual(["Cancel", "Revise request"]);
  select(3);
  expect(surface.deck!.conversation?.reply).toBe("I arranged the settings as a list.");
  expect(surface.deck!.controls).toEqual([]);
  select(0);
  const history = surface.layoutVersions!;
  expect(history).toHaveLength(2);
  act(() => history.find(v => !v.selected)!.select());
  expect(surface.deck!.conversation).toBeUndefined();
  expect(surface.deck!.trail!.active).toBe(0);
  expect(request.mock.calls.every(([p]) => !p.endsWith("/regenerate"))).toBe(true);
});

it("cancels a directory proposal in place, preserves its transcript across reloads, and retries a failed cancel", async () => {
  const saved = scenes(), ordinary = vi.fn(), reply = "Ready for another layout.";
  const rows: {id:string; instruction:string; previous:Scene; reply:string; eligible:boolean; canceled?:boolean}[] = [];
  let cancelAttempts = 0, release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  const request = vi.fn(async (path: string, method = "GET", body?: unknown) => {
    if (path.includes("/session-layouts?")) return rows.map(row => ({...row}));
    if (path.endsWith("/preview")) {
      const {directory, instruction, scene} = body as {directory:{id:string}; instruction:string; scene:Scene};
      const row = {id:directory.id, instruction, previous:scene, reply, eligible:true};
      rows.push(row);
      return {...row};
    }
    if (path.endsWith("/cancel")) {
      if (++cancelAttempts === 1) throw new TypeError("offline");
      await gate;
      rows[0]!.canceled = true;
      return null;
    }
    return saved.request(path, method, body);
  });
  const group = {id:"search-0", label:"All settings", start:0, open:vi.fn()};
  const app = () => <GeneratedUtility scope="settings" items={items()} schema={schema} directoryGoal="work"
    request={request} view={{...view,ask:ordinary}} pagination={{start:0,noun:"Settings",selectStart:vi.fn(),
      trail:{authorityKey:"verified",active:0,groups:[group]}}} />;
  const calls = (ending: string) => request.mock.calls.filter(([path]) => path.endsWith(ending));
  const action = (name:string) => surface.deck!.controls.find(a => a.label === name)!;
  const open = (i:number) => act(() => surface.deck!.trail!.groups[i]!.open());
  const mounted = render(app());
  await waitFor(() => expect(surface.feedbackActions!.some(a => !a.disabled)).toBe(true));
  await act(async () => surface.ask!("Regenerate this view as a grid"));
  await waitFor(() => expect(action("Cancel")).toBeDefined());
  const conversation = {...surface.deck!.conversation!};
  const stop = surface.deck!.trail!.groups[1]!.id;
  const stale = action("Cancel"), generate = action("Generate layout");
  open(0);
  await act(async () => stale.invoke());
  expect(cancelAttempts).toBe(0);
  open(1);
  await act(async () => action("Cancel").invoke());
  expect(surface.deck!.notice).toMatch(/couldn’t cancel/i);
  expect(surface.deck!.controls.map(a=>a.label)).toEqual(["Cancel","Generate layout"]);
  expect(calls("/usage")).toHaveLength(0);
  let completion: unknown;
  act(() => { const cancel = action("Cancel"); completion = cancel.invoke(); cancel.invoke(); generate.invoke(); });
  expect(action("Generate layout").disabled).toBe(true);
  open(0);
  await act(async () => { release(); await completion; });
  expect(surface.deck!.trail!.active).toBe(0);
  expect(surface.deck!.notice).toBeUndefined();
  open(1);
  const checkCanceled = () => {
    expect(surface.deck!.trail!.groups[1]?.id).toBe(stop);
    expect(surface.deck!.notice).toBe("Canceled");
    expect(surface.deck!.conversation).toEqual(conversation);
    expect(surface.deck!.controls).toEqual([]);
    expect(surface.command).toBeUndefined();
    expect(surface.deck!.progress).toBeUndefined();
  };
  checkCanceled();
  await act(async () => { stale.invoke(); generate.invoke(); });
  const directory = {goal:"work",surface:"settings",group:"search-0",id:rows[0]!.id};
  expect(calls("/cancel").map(call => call[2])).toEqual([{directory},{directory}]);
  expect(calls("/usage").map(call => call[2])).toEqual([{action:"cancel",eventId:directory.id}]);
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  mounted.unmount();
  render(app());
  await waitFor(() => expect(surface.deck!.trail!.groups).toHaveLength(2));
  open(1); checkCanceled();
  expect(calls("/usage")).toHaveLength(1);
  act(() => surface.ask!("Help me plan the project"));
  expect(ordinary).toHaveBeenCalledWith("Help me plan the project");
  await act(async () => surface.ask!("give me a different layout"));
  expect(surface.deck!.trail!.groups).toHaveLength(3);
  expect(surface.deck!.trail!.groups[2]?.id).not.toBe(stop);
  expect(action("Generate layout")).toBeDefined();
  expect(calls("/regenerate")).toHaveLength(0);
});

it("reconciles a conflicting cancel with another tab’s in-flight confirmation and completed result", async () => {
  const fields = ["name","category"];
  const source: Scene = {version:1,kind:"collection",accent:"fern",fields,parts:[{type:"records",fields}]};
  const result: Scene = {...source,parts:[{type:"summary",fields}]};
  const draft = {id:"proposal",previous:source,instruction:"more detail",reply:"Ready.",eligible:true};
  let claimed = false, done = false;
  const request = vi.fn(async (path:string) => {
    if (path.includes("/session-layouts?")) return [{...draft, confirmed:claimed && !done, result:done ? result : undefined}];
    if (path.endsWith("/cancel")) {
      claimed = true;
      throw Object.assign(new Error("Conflict"), {status:409});
    }
    return {scene:source,default:source};
  });
  render(<GeneratedUtility scope="apps" schema={schema} items={items()} directoryGoal="apps-work"
    request={request} view={view} pagination={{noun:"Apps",start:0,selectStart:vi.fn()}} />);
  const open = (i:number) => act(() => surface.deck!.trail!.groups[i]!.open());
  await waitFor(() => expect(surface.deck!.trail!.groups).toHaveLength(2));
  open(1);
  await act(async () => surface.deck!.controls.find(a=>a.label==="Cancel")!.invoke());
  await waitFor(() => expect(surface.deck!.notice).toBe("Generation requested"));
  expect(surface.deck!.controls).toEqual([]);
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  done = true;
  open(0); open(1);
  await waitFor(() => expect(surface.deck!.notice).toBeUndefined());
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  expect(surface.deck!.trail!.active).toBe(1);
  expect(surface.deck!.notice).toBeUndefined();
  expect(surface.deck!.controls).toEqual([]);
  open(0);
  expect(surface.deck!.choices.layout).toBe("grid");
  expect(request.mock.calls.filter(([p]) => p.endsWith("/regenerate") || p.endsWith("/usage"))).toEqual([]);
});

it("restores an inactive attempt on its original conversation and preserves the original proposal on retry", async () => {
  const fields = ["name","category"];
  const source: Scene = {version:1,kind:"collection",accent:"fern",fields,parts:[{type:"records",fields}]};
  const result: Scene = {...source,parts:[{type:"summary",fields}]};
  const id = "c142ce3f-d5a6-4b88-b789-82305c802a91", instruction = "Use a different layout";
  const request = vi.fn(async (path:string, _method?:string, _body?:unknown) => {
    if (path.includes("/session-layouts?")) return [{id,previous:source,instruction,reply:"Ready.",eligible:true,retryable:true}];
    return path.endsWith("/regenerate") ? {scene:result} : {scene:source,default:source};
  });
  render(<GeneratedUtility scope="settings" schema={schema} items={items()} directoryGoal="work" request={request}
    view={view} pagination={{noun:"Settings", start:0, selectStart:vi.fn(),
      trail:{authorityKey:"user",active:0,groups:[{id:"search-0",label:"All settings",start:0,open:vi.fn()}]}}} />);
  await waitFor(() => expect(surface.deck!.trail!.groups).toHaveLength(2));
  const regenerate = () => request.mock.calls.filter(([path])=>path.endsWith("/regenerate"));
  act(() => surface.deck!.trail!.groups[1]!.open());
  expect(surface.deck!.progress?.state).toBe("error");
  expect(surface.deck!.controls.map(a=>a.label)).toEqual(["Try again"]);
  expect(regenerate()).toHaveLength(0);
  await act(async () => surface.deck!.controls[0]!.invoke());
  await waitFor(() => expect(surface.deck!.progress).toBeUndefined());
  const post = regenerate()[0]![2] as {requestId:string};
  expect(post).toMatchObject({confirmed:true, instruction, scene:source,
    directory:{id,goal:"work",surface:"settings",group:"search-0"}});
  expect(post.requestId).not.toBe(id);
});

it("appends layout follow-ups to one segment and links only related segments across generated results", async () => {
  const fields = ["name","category"];
  const source: Scene = {version:1,kind:"collection",accent:"fern",fields,parts:[{type:"records",fields}]};
  const result: Scene = {...source,parts:[{type:"summary",fields}]};
  type Stop = {id:string; segmentId:string; threadId:string; instruction:string; previous:Scene;
    result?:Scene; reply:string; eligible:boolean; superseded?:boolean; canceled?:boolean};
  const rows:Stop[] = [], ordinary = vi.fn();
  const request = vi.fn(async (path:string, _method?:string, body?:unknown) => {
    if (path.includes("/session-layouts?")) return rows.map(row => ({...row}));
    if (path.endsWith("/usage")) return {};
    const wire = body as {directory:{id:string; follows?:string; continues?:string}; instruction:string;scene:Scene};
    if (path.endsWith("/preview")) {
      const {id, follows, continues} = wire.directory, prior = rows.find(row => row.id === (follows ?? continues));
      if (prior && follows) prior.superseded = true;
      const row: Stop = {id, segmentId:follows ? prior!.segmentId : id, threadId:prior?.threadId ?? id,
        instruction:wire.instruction, previous:wire.scene, reply:"", eligible:true};
      rows.push(row);
      return {...row};
    }
    if (path.endsWith("/regenerate")) {
      const row = rows.find(row => row.id === wire.directory.id)!;
      row.result = result;
      row.reply = generatedReply;
      return {scene:result, reply:row.reply};
    }
    if (path.endsWith("/cancel")) { rows.find(row=>row.id === wire.directory.id)!.canceled = true; return null; }
    return {scene:source,default:source};
  });
  const ui = () => <GeneratedUtility scope="settings" schema={schema} items={items()} directoryGoal="work" request={request}
    view={{...view,ask:ordinary}} pagination={{noun:"Settings",start:0,selectStart:vi.fn(),trail:{
      authorityKey:"work",active:0,groups:[{id:"search-0",label:"All",start:0,open:vi.fn()}]}}} />;
  const ask = (s:string) => act(async () => surface.ask!(s));
  const open = (i:number) => act(() => surface.deck!.trail!.groups[i]!.open());
  const action = (name:string) => surface.deck!.controls.find(a=>a.label===name)!;
  const calls = (suffix:string) => request.mock.calls.filter(([path])=>path.endsWith(suffix));
  const mounted = render(ui());
  await waitFor(()=>expect(surface.feedbackActions!.some(a=>!a.disabled)).toBe(true));
  await ask("regenerate this view");
  const firstStop = surface.deck!.sourceKey, staleGenerate = action("Generate layout"), staleCancel = action("Cancel");
  await ask("make it roomier");
  expect(surface.deck!.sourceKey).toBe(firstStop);
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  expect(surface.deck!.conversation!.messages).toEqual([
    {speaker:"You",text:"regenerate this view"},
    {speaker:"You",text:"make it roomier"},
  ]);
  expect(surface.deck!.conversation!.previous).toBeUndefined();
  expect(surface.deck!.conversation!.next).toBeUndefined();
  expect(calls("/preview")[1]![2]).toMatchObject({directory:{follows:rows[0]!.id,id:rows[1]!.id}});
  await act(async () => {staleGenerate.invoke(); staleCancel.invoke();});
  expect(calls("/regenerate")).toHaveLength(0);
  expect(calls("/cancel")).toHaveLength(0);
  await ask("Summarize my meeting");
  expect(ordinary).toHaveBeenCalledWith("Summarize my meeting");
  expect(rows).toHaveLength(2);
  await act(async () => action("Generate layout").invoke());
  expect(calls("/regenerate")[0]![2]).toMatchObject({directory:{id:rows[1]!.id}, instruction:"make it roomier"});
  expect((calls("/regenerate")[0]![2] as {directory:object}).directory).not.toHaveProperty("follows");
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  expect(surface.deck!.trail!.active).toBe(0);
  await ask("Use a grid");
  expect(calls("/preview")[2]![2]).toMatchObject({directory:{continues:rows[1]!.id,id:rows[2]!.id}});
  expect(surface.deck!.trail!.groups).toHaveLength(3);
  expect(surface.deck!.sourceKey).not.toBe(firstStop);
  act(()=>surface.deck!.conversation!.previous!());
  expect(surface.deck!.sourceKey).toBe(firstStop);
  expect(surface.deck!.controls).toEqual([]);
  act(()=>surface.deck!.conversation!.next!());
  expect(surface.deck!.conversation!.request).toBe("Use a grid");
  await act(async ()=>action("Cancel").invoke());
  await ask("give me another layout");
  expect(surface.deck!.conversation!.previous).toBeUndefined();
  expect(surface.deck!.conversation!.next).toBeUndefined();
  expect(calls("/preview")[3]![2]).toMatchObject({directory:{id:rows[3]!.id}});
  expect((calls("/preview")[3]![2] as {directory:object}).directory).not.toHaveProperty("follows");
  expect((calls("/preview")[3]![2] as {directory:object}).directory).not.toHaveProperty("continues");
  mounted.unmount(); render(ui());
  await waitFor(()=>expect(surface.deck!.trail!.groups).toHaveLength(4));
  open(1);
  expect(surface.deck!.conversation!.messages?.map(m=>m.text)).toEqual(["regenerate this view","make it roomier",generatedReply]);
  expect(surface.deck!.controls).toEqual([]);
  act(()=>surface.deck!.conversation!.next!());
  expect(surface.deck!.notice).toBe("Canceled");
  expect(surface.deck!.conversation!.previous).toBeDefined();
  expect(surface.deck!.conversation!.next).toBeUndefined();
  open(3);
  expect(surface.deck!.conversation!.previous).toBeUndefined();
  expect(surface.deck!.conversation!.next).toBeUndefined();
  expect(calls("/regenerate")).toHaveLength(1);
});

it("restores the winning follow-up from another tab and leaves an unaccepted reply editable", async () => {
  const fields = ["name","category"];
  const scene: Scene = {version:1,kind:"collection",accent:"fern",fields,parts:[{type:"records",fields}]};
  const base = {id:"original",segmentId:"original",threadId:"original",previous:scene,instruction:"Use a grid",reply:"Ready.",eligible:true};
  const winner = {...base,id:"newest",instruction:"More space",reply:"Ready for more space."};
  const finalReply = {...base,id:"another",instruction:"A list",reply:"Ready for a list."};
  let conflict = false, advanced = false;
  const request = vi.fn(async (path:string) => {
    if (path.includes("/session-layouts?")) return advanced ? [{...base,superseded:true},{...winner,superseded:true},finalReply]
      : conflict ? [{...base,superseded:true},winner] : [base];
    if (path.endsWith("/preview")) {
      conflict = true;
      throw Object.assign(new Error("Newer reply"), {status:409});
    }
    if (path.endsWith("/regenerate")) {
      advanced = true;
      throw Object.assign(new Error("Superseded"), {status:409});
    }
    return {scene,default:scene};
  });
  const ordinary = vi.fn();
  render(<GeneratedUtility scope="settings" schema={schema} items={items()} directoryGoal="work" request={request}
    view={{...view,ask:ordinary}} pagination={{noun:"Settings",start:0,selectStart:vi.fn(),trail:{
      authorityKey:"work",active:0,groups:[{id:"search-0",label:"All",start:0,open:vi.fn()}]}}} />);
  await waitFor(()=>expect(surface.deck!.trail!.groups).toHaveLength(2));
  act(()=>surface.deck!.trail!.groups[1]!.open());
  const oldGenerate = surface.deck!.controls.find(a=>a.label==="Generate layout")!;
  await act(async ()=>surface.ask!("Airier please"));
  await waitFor(()=>expect(surface.deck!.conversation!.request).toBe(winner.instruction));
  expect(surface.deck!.conversation!.messages?.map(m=>m.text)).toEqual([base.instruction,winner.instruction]);
  expect(surface.deck!.trail!.groups).toHaveLength(2);
  expect(surface.command!.initialValue).toBe("Airier please");
  expect(ordinary).not.toHaveBeenCalled();
  await act(async ()=>oldGenerate.invoke());
  expect(request.mock.calls.filter(([path])=>path.endsWith("/regenerate") || path.endsWith("/cancel"))).toEqual([]);
  act(()=>surface.command!.cancel());
  await act(async ()=>surface.deck!.controls.find(a=>a.label==="Generate layout")!.invoke());
  await waitFor(()=>expect(surface.deck!.conversation?.request).toBe(finalReply.instruction));
  expect(surface.deck!.progress).toBeUndefined();
  expect(surface.deck!.trail!.groups).toHaveLength(2);
});
