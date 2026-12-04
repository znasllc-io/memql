import { useState } from "react";
import { flushSync } from "react-dom";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  within,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { canvasRect as rect } from "./canvasRect";
import { Canvas, type CanvasView } from "../src/Canvas";
import type { ChoiceDeck } from "../src/choiceDeck";
import { JourneyRail, singleStop } from "../src/journeyRail";
import { Journey } from "../src/navigation";
import type { Frame } from "../src/graphics.js";

const gpu = vi.hoisted(() => ({
  draw: vi.fn<(state: Frame) => void>(),
  isDeckTurning: vi.fn(() => false),
  dispose: vi.fn(),
}));
vi.mock("../src/graphics.js", () => ({ graphics: () => gpu }));

beforeEach(() => {
  vi.stubGlobal("Path2D", class {});
  vi.stubGlobal("matchMedia", () => ({ matches: false }));
  const ctx = new Proxy(
    {
      measureText: (s: string) => ({ width: s.length * 7 }),
      createLinearGradient: () => ({ addColorStop() {} }),
    },
    { get: (o, k) => Reflect.get(o, k) ?? (() => {}) },
  );
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(
    (() => ctx) as typeof HTMLCanvasElement.prototype.getContext,
  );
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  gpu.draw.mockClear();
  gpu.isDeckTurning.mockReset();
});

const select = vi.fn();
const save = vi.fn();
const makeDeck = (count: number) => ({
  noun: "Apps",
  choices: {
    layout: "grid" as const,
    items: Array.from({ length: count }, (_, i) => ({
      id: String(i),
      title: "App " + i,
      detail: "Authorized operations",
      action: () => select(i),
      selected: false,
    })),
  },
  limit: 3,
  controls: [
    { label: "Save", invoke: save },
    { label: "Cancel", invoke: vi.fn() },
  ],
});

function Surface({
  source = "one",
  count = 30,
  onPages,
}: {
  source?: string;
  count?: number;
  onPages?: ChoiceDeck["onPages"];
}) {
  const [start, selectStart] = useState(0);
  const view: CanvasView = {
    key: "apps",
    heading: "Apps",
    subtitle: "Choose an app.",
    actions: [{ label: "Search", invoke: vi.fn() }],
    hiveHome: { label: "Hive", invoke: vi.fn() },
    secondaryActions: [{ label: "Settings", invoke: vi.fn() }],
    ask: vi.fn(),
    feedbackActions: ["like", "dislike", "regenerate"].map((glyph) => ({
      glyph,
      label: glyph,
      invoke: vi.fn(),
    })),
    deck: {
      ...makeDeck(count),
      sourceKey: source,
      start,
      selectStart,
      onPages,
    },
  };
  return <Canvas view={view} />;
}
const group = (label: string) => screen.getByRole("group", { name: label });
const card = (name: string) => screen.getByRole("button", { name });
const current = () =>
  within(group("Page navigation")).getByRole("button", { current: "page" });
const frame = () => gpu.draw.mock.lastCall![0].deck!;


it.each([
  [320, 568],
  [667, 375],
  [568, 320],
  [1440, 900],
])(
  "scrolls the generated choices from the left with stationary controls at %i×%i",
  (w, h) => {
    vi.stubGlobal("innerWidth", w);
    vi.stubGlobal("innerHeight", h);
    render(<Surface />);
    const list = screen.getByRole("scrollbar", {name:"Apps position"});
    const before = frame(), saveSpot = rect(card("Save")), track = rect(list);
    expect(screen.queryByRole("button",{name:/^(Previous|Next)\b/})).toBeNull();
    expect(screen.queryByRole("group",{name:"Page navigation"})).toBeNull();
    expect(track.w).toBe(44);
    expect(track.x + track.w).toBeLessThanOrEqual(rect(card("App 0")).x);
    expect(before.box.w).toBeGreaterThan(w * .59);
    act(() => list.focus());
    fireEvent.keyDown(list, {key:"ArrowDown"});
    expect(Number(list.getAttribute("aria-valuenow"))).toBeGreaterThan(0);
    expect(frame().rail).toBeUndefined();
    expect(frame().box).toEqual(before.box);
    expect(frame().revision).toBe(before.revision);
    expect(rect(card("Save"))).toEqual(saveSpot);
    expect(document.activeElement).toBe(list);
    fireEvent.keyDown(list, {key:"End"});
    expect(card("App 29")).toBeTruthy();
    gpu.isDeckTurning.mockReturnValue(true);
    select.mockClear();
    save.mockClear();
    fireEvent.click(card("App 29"), {detail:1});
    expect(select).not.toHaveBeenCalled();
    fireEvent.click(card("Save"), {detail:1});
    expect(save).toHaveBeenCalledOnce();
    fireEvent.click(card("App 29"), {detail:0});
    expect(select).toHaveBeenCalledWith(29);
  },
);

it("shows a left position control only while more choices are reachable", () => {
  const onPages = vi.fn();
  const view = render(<Surface count={1} onPages={onPages} />);
  const slider = () => screen.queryByRole("scrollbar", {name:"Apps position"});
  expect(slider()).toBeNull();
  expect(onPages).toHaveBeenLastCalledWith([0], 0);
  view.rerender(<Surface count={4} onPages={onPages} />);
  expect(slider()).toBeTruthy();
  expect(frame().rail).toBeUndefined();
  fireEvent.keyDown(slider()!, {key:"ArrowDown"});
  expect(card("App 3")).toBeTruthy();
  view.rerender(<Surface count={1} onPages={onPages} />);
  expect(slider()).toBeNull();
});

it("scrolls an automatic list by pixels to its final row without a page or rail turn", () => {
  vi.stubGlobal("innerWidth", 360);
  vi.stubGlobal("innerHeight", 610);
  function Settings() {
    const [start, selectStart] = useState(0);
    const deck = makeDeck(5);
    return <Canvas view={{key:"settings", heading:"Settings", ask:vi.fn(), deck:{
      ...deck, noun:"Settings", limit:undefined, start, selectStart,
      choices:{...deck.choices, layout:"stack", items:deck.choices.items.map((choice,i) => ({
        ...choice, group:i<4?"Choices":"Workspace", detail:"A descriptive subtitle that uses two lines on this phone.",
      }))},
    }}}/>;
  }
  render(<Settings/>);
  const range = screen.getByRole("scrollbar", {name:"Settings position"});
  const box = frame().box;
  expect(range.getAttribute("aria-valuenow")).toBe("0");
  const before = rect(card("App 0"));
  const saveSpot = rect(card("Save"));
  fireEvent.wheel(card("App 0"), {deltaY:8, clientX:box.x+10,clientY:box.y+40});
  expect(range.getAttribute("aria-valuenow")).toBe("8");
  expect(rect(card("App 0")).y).toBe(before.y - 8);
  expect(rect(card("Save"))).toEqual(saveSpot);
  fireEvent.keyDown(range,{key:"End"});
  expect(card("App 4")).toBeTruthy();
  expect(range.getAttribute("aria-valuenow")).toBe(range.getAttribute("aria-valuemax"));
  fireEvent.keyDown(range,{key:"Home"});
  expect(range.getAttribute("aria-valuenow")).toBe("0");
  expect(rect(card("App 0"))).toEqual(before);
  expect(frame().page).toBe(0);
  expect(frame().rail).toBeUndefined();
  expect(screen.queryByRole("button",{name:/^(Next|Previous)\b/})).toBeNull();
});

it("keeps further cursor batches in one collection and preserves a separate detail stop", () => {
  vi.stubGlobal("innerWidth", 360);
  vi.stubGlobal("innerHeight", 620);
  const rows = Array.from({length:10}, (_,i) => ({title:"Record " + i}));
  const entries = [{title:"Records",kind:"section" as const,anchor:"results"}, ...rows,
    {title:"More records",kind:"section" as const,scrollAnchor:"second-batch"}, ...rows];
  const view = {key:"collection",heading:"Records",receipt:{anchor:"results",leftScroll:true},entries};
  const mounted = render(<Canvas view={view}/>);
  const slider = () => screen.getByRole("scrollbar",{name:"Records position"});
  fireEvent.keyDown(slider(),{key:"End"});
  expect(slider().getAttribute("aria-valuenow")).toBe(slider().getAttribute("aria-valuemax"));
  expect(screen.queryByRole("group",{name:"Page navigation"})).toBeNull();
  mounted.rerender(<Canvas view={{...view,entries:[...entries,{title:"Detail",kind:"section",anchor:"detail"},{title:"Updated today"}]}}/>);
  expect(current().getAttribute("aria-label")).toBe("Current group 1 of 2");
  fireEvent.click(card("Go to group 2 of 2"));
  expect(current().getAttribute("aria-description")).toBe("Detail");
  fireEvent.click(card("Go to group 1 of 2"));
  expect(current().getAttribute("aria-description")).toBe("Records");
  expect(slider().getAttribute("aria-valuenow")).toBe("0");
});

it.each([[380, 680], [1024, 768]])("keeps a generated receipt's footer below its choices at %i×%i", (w, h) => {
  vi.stubGlobal("innerWidth", w);
  vi.stubGlobal("innerHeight", h);
  const item = {id:"one", title:"Workspace settings", detail:"Open your workspace configuration.", action:vi.fn()};
  render(<Canvas view={{
    key:"receipt", heading:"Settings", receipt:{anchor:"batch"},
    feedbackHeading:{label:"Settings", detail:"1 total", announcement:"Settings, 1 total"},
    feedbackActions:[{label:"Regenerate visual", glyph:"regenerate", invoke:vi.fn()}],
    entries:[{title:"", anchor:"batch", choices:{layout:"stack", items:[item]}}],
  }}/>);
  const disclosure = rect(card("Layout feedback options"));
  const row = rect(card("Workspace settings"));
  expect(disclosure.y - (row.y + row.h)).toBeGreaterThanOrEqual(0);
  expect(row.h).toBeGreaterThanOrEqual(44);
});

it("fits a section caption and full setting target above the footer on a landscape phone", () => {
  vi.stubGlobal("innerWidth", 667);
  vi.stubGlobal("innerHeight", 375);
  const deck = makeDeck(1);
  render(<Canvas view={{
    key: "settings", heading: "Settings",
    subtitle: "Manage settings for Meli.", ask: vi.fn(),
    actions: [{ label: "Search", invoke: vi.fn() }],
    hiveHome: { label: "Your Hive", invoke: vi.fn() },
    secondaryActions: [{ label: "Apps", invoke: vi.fn() }],
    feedbackActions: ["like", "dislike", "regenerate"].map(glyph => ({ glyph, label: glyph, invoke: vi.fn() })),
    deck: {
      ...deck, noun: "Settings", start: 0, selectStart: vi.fn(),
      choices: { layout: "grid", items: [
        { id: "device", group: "Appearance", title: "Follow device", selected: true, action: vi.fn() },
      ] },
    },
  }} />);
  const body = frame().box;
  const choice = rect(card("Follow device"));
  expect(choice.h).toBeGreaterThanOrEqual(44);
  expect(choice.y - body.y).toBeGreaterThanOrEqual(19);
  expect(choice.y + choice.h).toBeLessThanOrEqual(rect(card("Cancel")).y);
  expect(screen.queryByRole("group", { name: "Page navigation" })).toBeNull();
  expect(frame().rail).toBeUndefined();
});

it("returns from a generated result through the same rail as its originating work", () => {
  const journey = new JourneyRail();
  const work = {}, result = {}, go = vi.fn();
  journey.forVisit([work], 0, go, vi.fn()).bind(singleStop("New work"), "New work");
  journey.push(work, result, { type: "result", app: "fleet", tool: "signals", label: "List signals", data: [], schema: {}, path: "root" });
  const ui = render(<Canvas view={{
    key: "result", heading: "List signals", trail: "Fleet", subtitle: "8 records",
    journeyRail: journey.forVisit([work, result], 1, go, vi.fn()),
    hiveHome: { label: "Your Hive", invoke: vi.fn() },
    deck: { ...makeDeck(1), start: 0, selectStart: vi.fn() },
  }} />);
  expect(screen.getByRole("status").textContent).toContain("Fleet · 8 records");
  expect(screen.queryByRole("button", { name: /back to previous view/i })).toBeNull();
  const center = rect(current());
  fireEvent.click(card("Go to group 1 of 2"));
  expect(go).toHaveBeenCalledWith(0);
  journey.leave(result, work, -1);
  ui.rerender(<Canvas view={{
    key: "work", heading: "New work", journeyRail: journey.forVisit([work, result], 0, go, vi.fn()),
    ask: vi.fn(), entries: [],
  }} />);
  expect(current().getAttribute("aria-label")).toBe("Current group 1 of 2");
  expect(rect(current())).toEqual(center);
  fireEvent.click(card("Go to group 2 of 2"));
  expect(go).toHaveBeenCalledWith(1);
});

it("rolls Hive periods without exposing or claiming a route rail", () => {
  const journey = new Journey({ type: "time", path: [] });
  const go = vi.fn();
  const view = (heading: string): CanvasView => ({
    key: heading, heading, hive: true, emptyHive: {}, entries: [],
    journeyRail: journey.rail.forVisit(journey.positions, journey.index, go, vi.fn()),
  });
  const ui = render(<Canvas view={view("Your Hive")} />);
  for (const path of [["2026"], ["2026", "12"]]) {
    journey.push({ type: "time", path });
    ui.rerender(<Canvas view={view(path.join("/"))} />);
    expect(frame().rail).toBeUndefined();
    expect(frame().entry?.take()?.box.h).toBeGreaterThan(0);
    expect(screen.queryByRole("group", { name: "Page navigation" })).toBeNull();
    const surface = document.querySelector(".contour")!;
    fireEvent.wheel(surface, { clientX: innerWidth - 20, clientY: innerHeight / 2, deltaY: -100 });
    fireEvent.keyDown(surface, { key: "PageUp" });
    expect(go).not.toHaveBeenCalled();
  }
});

it("clips the body to the space between its header and composer when a software keyboard reduces height", () => {
  vi.stubGlobal("innerWidth", 320);
  vi.stubGlobal("innerHeight", 265);
  render(<Surface />);
  const shelf = rect(screen.getByRole("toolbar", { name: "Work actions" }));
  const composer = rect(screen.getByRole("textbox", { name: "Ask the agent" }));
  for (const hit of document.querySelectorAll<HTMLElement>(
    "[data-work-content]",
  )) {
    const box = rect(hit);
    expect(box.y).toBeGreaterThanOrEqual(shelf.y + shelf.h);
    expect(box.y + box.h).toBeLessThanOrEqual(composer.y);
  }
});

it("appends a filtered group, restores a specific previous page, and keeps the label above the animation", () => {
  vi.stubGlobal("innerWidth", 1280);
  vi.stubGlobal("innerHeight", 850);
  const ctx = document.createElement("canvas").getContext("2d")!;
  const paint = vi.fn();
  ctx.fillText = paint;
  function Directory() {
    const [state, set] = useState({ id: 0, stored: [6], serial: 0, from: 0 });
    const groups = state.stored.map((start, i) => ({
      id: "g" + i,
      label: i ? "Search “nothing”" : "All apps",
      start,
      open: (offset = start) =>
        set((s) => ({
          ...s,
          id: i,
          stored: s.stored.map((v, j) => (j === i ? offset : v)),
          serial: s.serial + 1,
          from: s.id,
        })),
    }));
    const deck: ChoiceDeck = {
      ...makeDeck(state.id ? 0 : 10),
      sourceKey: "g" + state.id,
      filtered: !!state.id,
      start: state.stored[state.id]!,
      selectStart: (offset) => groups[state.id]!.open(offset),
      trail: {
        active: state.id,
        groups,
        authorityKey: "Apps allowed",
        transition: state.serial
          ? {
              serial: state.serial,
              from: "g" + state.from,
              to: "g" + state.id,
              direction: state.id > state.from ? "forward" : "backward",
            }
          : undefined,
      },
    };
    return (
      <Canvas
        view={{
          key: "search",
          heading: "Directory",
          deck,
          ask: vi.fn(),
          actions: [
            {
              label: "Search",
              invoke: () =>
                set((s) => ({
                  ...s,
                  id: 1,
                  stored: [s.stored[0]!, 0],
                  serial: s.serial + 1,
                  from: s.id,
                })),
            },
          ],
        }}
      />
    );
  }
  render(<Directory />);
  const headerPos = (s: string) =>
    paint.mock.calls
      .filter((args) => args[0] === s)
      .at(-1)!
      .slice(1, 3);
  const origin = headerPos("Apps");
  expect(origin[1]).toBeLessThan(frame().box.y);
  expect(screen.queryByRole("group",{name:"Page navigation"})).toBeNull();
  expect(card("App 6")).toBeTruthy();
  fireEvent.click(card("Search"));
  expect(current().getAttribute("aria-label")).toBe("Current group 2 of 2");
  expect(current().getAttribute("aria-description")).toBe("Search “nothing”");
  expect(headerPos("Search results")).toEqual(origin);
  const prior = card("Go to group 1 of 2");
  expect(prior.getAttribute("aria-description")).toBe("All apps");
  fireEvent.click(prior);
  expect(card("App 6")).toBeTruthy();
  expect(current().getAttribute("aria-label")).toBe("Current group 1 of 2");
  const body = frame().box;
  fireEvent.wheel(card("App 6"), {deltaY:100,clientX:body.x+8,clientY:body.y+8});
  expect(card("App 9")).toBeTruthy();
  expect(current().getAttribute("aria-label")).toBe("Current group 1 of 2");
  fireEvent.keyDown(document.body,{key:"Home"});
  expect(card("App 0")).toBeTruthy();
  act(() => current().focus());
  fireEvent.keyDown(current(), {key:"End"});
  expect(current().getAttribute("aria-label")).toBe("Current group 2 of 2");
  expect(document.activeElement).toBe(current());
});

it("announces the visible revision step and keeps its previous-group target available", () => {
  const prior = vi.fn();
  const progress = { id: "second", message: "Saving your Settings layout", state: "loading" as const };
  render(<Canvas view={{
    key: "settings", heading: "Settings", subtitle: "Workspace preferences", ask: vi.fn(),
    deck: {
      ...makeDeck(0), start: 0, selectStart: vi.fn(), controls: [], noun: "Settings", progress, progressTotal: 4,
      trail: { authorityKey: "owner", active: 1, groups: [
        { id: "first", label: "Original settings", start: 0, open: prior },
        { id: "second", label: "New layout", start: 0, open: vi.fn() },
      ] },
    },
  }} />);
  expect(screen.getByRole("status").textContent).toContain(progress.message);
  expect(screen.getByRole("status").textContent).not.toContain("None available");
  expect(frame().progress).toEqual(progress);
  fireEvent.click(card("Go to group 1 of 2"));
  expect(prior).toHaveBeenCalledWith();
});

it("tabs into the current rail dot and clears its focus when a wheel turn takes over", () => {
  const ctx = document.createElement("canvas").getContext("2d")!;
  const arc = vi.fn<CanvasRenderingContext2D["arc"]>();
  ctx.arc = arc;
  function Groups() {
    const [active, set] = useState(0);
    const groups = ["All apps", "Fleet", "Filed"].map((label,index) => ({id:label,label,start:0,open:()=>set(index)}));
    return <Canvas view={{key:"apps",heading:"Apps",deck:{ ...makeDeck(1),start:0,selectStart:vi.fn(),
      trail:{active,groups,authorityKey:"apps"} }}}/>;
  }
  render(<Groups />);
  const tabStops = () => within(group("Page navigation")).getAllByRole("button").filter(dot => dot.tabIndex === 0);
  const first = current();
  expect(tabStops()).toEqual([first]);
  act(() => first.focus());
  fireEvent.keyDown(first, {key:"ArrowDown"});
  const second = current();
  expect(second).not.toBe(first);
  expect(document.activeElement).toBe(second);
  expect(tabStops()).toEqual([second]);
  const box = rect(second);
  expect(arc).not.toHaveBeenCalledWith(box.x + box.w / 2, box.y + box.h / 2, 9, 0, Math.PI * 2);
  fireEvent.wheel(second, {deltaY:100, clientX:box.x + 22, clientY:box.y + 22});
  expect(current()).not.toBe(second);
  expect(document.activeElement).not.toBe(second);
  expect(tabStops()).toEqual([current()]);
});

it.each(["keyboard", "pointer"])(
  "announces a %s-submitted revision without focusing the active dot at dispatch or completion",
  (method) => {
    const groups = [
      { id: "original", label: "All settings", start: 0, open: vi.fn() },
      { id: "revision", label: "Another layout", start: 0, open: vi.fn() },
    ];
    let finish!: () => void;
    function Settings() {
      const [stage, setStage] = useState<"editing" | "loading" | "complete">("editing");
      finish = () => setStage("complete");
      return <Canvas view={{
        key: "settings", heading: "Settings", ask: vi.fn(),
        command: stage === "editing" ? {
          label: "Regenerate", id: 1, busy: false, cancel: vi.fn(),
          submit: () => setStage("loading"),
        } : undefined,
        deck: {
          ...makeDeck(stage === "loading" ? 0 : 1), noun: "Settings", start: 0, selectStart: vi.fn(),
          progress: stage === "loading" ? { id: "revision", state: "loading", message: "Saving your layout…" } : undefined,
          trail: { authorityKey: "owner", active: stage === "editing" ? 0 : 1,
            groups: stage === "editing" ? groups.slice(0, 1) : groups },
        },
      }} />;
    }
    render(<Settings />);
    const composer = screen.getByRole("textbox", { name: "Regenerate feedback note" });
    expect(document.activeElement).toBe(composer);
    fireEvent.change(composer, { target: { value: "Give me another view" } });
    if (method === "keyboard") fireEvent.keyDown(composer, { key: "Enter" });
    else {
      const submit = card("Submit Regenerate feedback");
      act(() => submit.focus());
      fireEvent.click(submit, { detail: 1 });
    }
    const status = screen.getByRole("status");
    expect(status.textContent).toContain("Saving your layout…");
    expect(document.activeElement).toBe(status);
    expect(current().matches(":focus-visible")).toBe(false);
    act(() => finish());
    expect(status.textContent).toContain("Settings, 1 total");
    expect(document.activeElement).toBe(status);
    expect(current().matches(":focus-visible")).toBe(false);
  },
);

it("delivers a pointer submission before dismissing the open feedback drawer", () => {
  const submit = vi.fn();
  render(<Canvas view={{
    key: "settings", heading: "Settings", ask: vi.fn(),
    feedbackActions: [{label: "Regenerate visual", invoke: vi.fn()}],
    command: {label: "Regenerate", id: 1, busy: false, cancel: vi.fn(), submit},
    deck: {...makeDeck(1), noun: "Settings", start: 0, selectStart: vi.fn()},
  }}/>);
  fireEvent.click(card("Layout feedback options"));
  expect(card("Regenerate visual")).toBeTruthy();
  fireEvent.change(screen.getByRole("textbox", {name: "Regenerate feedback note"}), {target: {value: "Try a different layout"}});
  const send = card("Submit Regenerate feedback");
  // A native click can commit updates between React's capture and bubble listeners.
  send.addEventListener("click", () => flushSync(() => {}), {once: true});
  fireEvent.click(send, {detail: 1});
  expect(submit).toHaveBeenCalledExactlyOnceWith("Try a different layout");
  expect(screen.queryByRole("button", {name: "Regenerate visual"})).toBeNull();
});

it("retains the same conversation revision when the eligibility check finishes and its controls appear", () => {
  const proposal = (checking: boolean): CanvasView => ({
    key: "settings", heading: "Settings", ask: vi.fn(),
    deck: {
      ...makeDeck(0), noun: "Settings", sourceKey: "first-proposal", start: 0, selectStart: vi.fn(),
      conversation: {request: "Use a grid.", reply: ""},
      notice: checking ? "Checking layout request…" : undefined,
      controls: checking ? [] : [
        {label: "Cancel", invoke: vi.fn()}, {label: "Generate layout", invoke: vi.fn()},
      ],
    },
  });
  const {rerender} = render(<Canvas view={proposal(true)}/>);
  const waiting = frame();
  rerender(<Canvas view={proposal(false)}/>);
  const ready = frame();
  expect(ready.revision).toBe(waiting.revision);
  expect(ready.box.y).toBeLessThan(waiting.box.y);
  expect(ready.box.h).not.toBe(waiting.box.h);
  expect(card("Generate layout")).toBeTruthy();
});

it.each(["auto", "show", "hide", "only"] as const)("uses one tab stop and keyboard selection with segmented icons set to %s, leaving its workspace action independent", choiceIcons => {
  vi.stubGlobal("innerWidth", 320);
  vi.stubGlobal("innerHeight", 700);
  const workspace = vi.fn();
  function Options() {
    const [choice, choose] = useState(0);
    return <Canvas view={{
      key: "settings", heading: "Settings",
      deck: {
        noun: "Settings", start: 0, selectStart: vi.fn(), controls: [],
        choices: { layout: "segmented", choiceIcons, items: [
          ...(["device", "sun", "moon"] as const).map((icon, index) => ({
            id: icon, title: ["Follow device", "Light", "Dark"][index]!,
            exclusiveGroup: "Appearance", group: "Appearance", icon,
            detail: icon + " detail", selected: index === choice, action: () => choose(index),
          })),
          { id: "workspace", title: "Workspace settings", group: "Workspace", action: workspace },
        ] },
      },
    }} />;
  }
  render(<Options />);
  const radios = within(screen.getByRole("radiogroup", { name: "Appearance" }));
  const checked = () => radios.getByRole("radio", { checked: true });
  expect(checked().getAttribute("aria-label")).toBe("Follow device");
  expect(radios.getAllByRole("radio").map((r) => r.tabIndex)).toEqual([0, -1, -1]);
  act(() => checked().focus());
  fireEvent.keyDown(checked(), { key: "ArrowLeft" });
  expect(checked().getAttribute("aria-label")).toBe("Dark");
  expect(document.activeElement).toBe(checked());
  fireEvent.keyDown(checked(), { key: "Home" });
  fireEvent.keyDown(checked(), { key: "ArrowRight" });
  expect(checked().getAttribute("aria-label")).toBe("Light");
  expect(radios.getAllByRole("radio").map((r) => r.tabIndex)).toEqual([-1, 0, -1]);
  for (const radio of radios.getAllByRole("radio")) {
    expect(rect(radio).w).toBeGreaterThanOrEqual(44);
    expect(rect(radio).h).toBeGreaterThanOrEqual(44);
  }
  fireEvent.click(card("Workspace settings"));
  expect(workspace).toHaveBeenCalledOnce();
  expect(checked().getAttribute("aria-label")).toBe("Light");
});

it.each(["stack", "grid"] as const)("exposes marker-free choices as keyboard-accessible pressed buttons in a %s", layout => {
  vi.stubGlobal("innerWidth", 320);
  vi.stubGlobal("innerHeight", 700);
  const workspace = vi.fn();
  function Options() {
    const [choice, choose] = useState("Light");
    return <Canvas view={{
      key: "settings", heading: "Settings",
      deck: {
        noun: "Settings", start: 0, selectStart: vi.fn(), controls: [],
        choices: {layout, selectionIndicator: "highlight", items: [
          ...["Light", "Dark"].map(title => ({
            id: title, title, selected: choice === title, action: () => choose(title),
          })),
          {id: "workspace", title: "Workspace settings", action: workspace},
        ]},
      },
    }}/>;
  }
  render(<Options/>);
  const dark = card("Dark");
  expect(dark).toBeInstanceOf(HTMLButtonElement);
  expect(dark.tabIndex).toBe(0);
  expect(rect(dark).h).toBeGreaterThanOrEqual(44);
  expect(dark.getAttribute("aria-pressed")).toBe("false");
  act(() => dark.focus());
  fireEvent.click(dark, {detail: 0});
  expect(card("Dark").getAttribute("aria-pressed")).toBe("true");
  expect(card("Light").getAttribute("aria-pressed")).toBe("false");
  expect(card("Workspace settings").hasAttribute("aria-pressed")).toBe(false);
  fireEvent.click(card("Workspace settings"));
  expect(workspace).toHaveBeenCalledOnce();
});

it("edits a field in the composer with its existing value selected, restoring focus after apply or Escape", () => {
  const submit = vi.fn();
  function Editor() {
    const [editing, edit] = useState(false);
    return <Canvas view={{
      key: "form", heading: "Edit connection", ask: vi.fn(), draftSeed: "original ask",
      actions: [{ label: "Edit Connection ID", invoke: () => edit(true) }],
      command: editing ? { purpose: "field", context: "Connection ID", label: "Set value", initialValue: "existing",
        id: 1, required: true, busy: false, submit: value => { submit(value); edit(false); }, cancel: () => edit(false) } : undefined,
    }} />;
  }
  render(<Editor />);
  const begin = () => {
    const trigger = screen.getByRole("button", { name: "Edit Connection ID" });
    act(() => trigger.focus());
    fireEvent.click(trigger);
    const input = screen.getByRole("textbox", { name: "Connection ID value" }) as HTMLInputElement;
    expect(input).toBe(document.activeElement);
    expect([input.selectionStart, input.selectionEnd]).toEqual([0, 8]);
    expect(input.getAttribute("aria-required")).toBe("true");
    return input;
  };
  const draft = begin();
  fireEvent.change(draft, { target: { value: "discard" } });
  fireEvent.keyDown(draft, { key: "Escape" });
  expect(submit).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Edit Connection ID" }));
  const input = begin();
  fireEvent.change(input, { target: { value: "  keep this  " } });
  fireEvent.click(screen.getByRole("button", { name: "Set value for Connection ID" }));
  expect(submit).toHaveBeenCalledExactlyOnceWith("  keep this  ");
  expect((screen.getByRole("textbox", { name: "Ask the agent" }) as HTMLInputElement).value).toBe("original ask");
});

it.each([[360,800], [1280,800]])("restores version history in the current rail group at %i×%i", (width,height) => {
  vi.stubGlobal("innerWidth", width);
  vi.stubGlobal("innerHeight", height);
  const restore = vi.fn();
  function Versions() {
    const [version, setVersion] = useState(2);
    const deck = {...makeDeck(1), noun:"Settings", start:0, selectStart:vi.fn(), controls:[],
      trail:{authorityKey:"work", active:0, groups:[
        {id:"settings",label:"Settings",start:0,open:vi.fn()},
        {id:"conversation",label:"Layout request",start:0,open:vi.fn()},
      ]}};
    return <Canvas view={{
      key:"settings",heading:"Settings", deck,
      feedbackActions:[{label:"Regenerate visual",glyph:"regenerate",invoke:vi.fn()}],
      layoutVersions:[2,1].map(n => ({id:String(n),label:"Version "+n,detail:n===1 ? "Grid" : "List",
        selected:n===version,select:()=>{restore(n);setVersion(n);}})),
    }} />;
  }
  render(<Versions />);
  const markers = () => Array.from(document.querySelectorAll("[data-deck-marker]"), el => el.getAttribute("data-deck-marker"));
  const initial = markers();
  expect(initial).toHaveLength(2);
  const open = () => { fireEvent.click(card("Layout feedback options")); fireEvent.click(card("Layout history")); };
  open();
  expect(markers()).toEqual(initial);
  expect(card("Version 2").getAttribute("aria-pressed")).toBe("true");
  expect(document.activeElement).toBe(card("Version 2"));
  expect(card("Version 1").getAttribute("aria-description")).toBe("Grid");
  fireEvent.click(card("Version 1"));
  expect(restore).toHaveBeenCalledExactlyOnceWith(1);
  expect(screen.queryByRole("button",{name:"Close history"})).toBeNull();
  expect(markers()).toEqual(initial);
  expect(document.activeElement).toBe(card("Layout feedback options"));
  open();
  expect(document.activeElement).toBe(card("Version 1"));
  fireEvent.keyDown(card("Version 1"),{key:"Escape"});
  expect(document.activeElement).toBe(card("Layout feedback options"));
  open();
  fireEvent.click(card("Close history"));
  expect(restore).toHaveBeenCalledTimes(1);
  expect(markers()).toEqual(initial);
});

it.each([[320, 265], [320, 568], [1280, 850]])(
  "keeps the expanded footer reachable below the body and clear of the rail and composer at %i×%i",
  async (width, height) => {
    vi.stubGlobal("innerWidth", width);
    vi.stubGlobal("innerHeight", height);
    const ctx = document.createElement("canvas").getContext("2d")!;
    let headingY = 0;
    ctx.fillText = (label, _x, y) => {
      if (label === "Settings") headingY = Math.max(headingY, y);
    };
    const saved = vi.fn();
    const feedbackActions = ["bookmark", "like", "dislike", "regenerate"].map(glyph => ({ glyph, label: glyph, invoke: saved }));
    function Deck({ pending = false }: { pending?: boolean }) {
      return <Canvas view={{ key: "settings", heading: "Settings", subtitle: "Choose a setting.", ask: vi.fn(),
        actions: [{ label: "Search", invoke: vi.fn() }], hiveHome: { label: "Your Hive", invoke: vi.fn() },
        feedbackActions: pending ? [] : feedbackActions, layoutVersions: [],
        deck: { ...makeDeck(12), noun: "Settings", start: 0, selectStart: vi.fn(),
          controls: [
            {label: "Cancel", emphasis: "secondary", invoke: vi.fn()},
            {label: "Save", emphasis: "primary", disabled: true, invoke: save},
          ],
          progress: pending ? { id: "layout", state: "loading", message: "Loading layout" } : undefined,
          progressTotal: 12,
        },
      }} />;
    }
    const mounted = render(<Deck />);
    const toggle = card("Layout feedback options"), before = rect(toggle);
    const choices = () => Array.from(document.querySelectorAll<HTMLButtonElement>('[aria-label^="App "]'), e => [e.getAttribute("aria-label"), rect(e)]);
    const initialCards = choices();
    const firstFooterAction = card("Cancel");
    const initialCancel = rect(firstFooterAction);
    const initialSave = rect(card("Save"));
    expect(before.x + before.w).toBeLessThanOrEqual(Math.min(initialCancel.x, initialSave.x));
    const pageMarker = screen.queryByRole("button", { current: "page" });
    const marked = pageMarker && rect(pageMarker);
    const field = rect(screen.getByRole("textbox", { name: "Ask the agent" }));
    fireEvent.click(toggle);
    if (marked) expect(rect(current())).toEqual(marked);
    expect(rect(toggle).x).toBe(before.x);
    const buttons = [toggle, ...within(group("View feedback")).getAllByRole("button")];
    const rects = buttons.flatMap(button => {
      const bounds = rect(button);
      expect([bounds.w, bounds.h]).toEqual([44, 44]);
      const strip = button.closest<HTMLElement>(".layout-options-strip");
      if (!strip) return [bounds];
      const viewport = rect(strip);
      const left = Math.max(viewport.x, bounds.x - strip.scrollLeft);
      const right = Math.min(viewport.x + viewport.w, bounds.x - strip.scrollLeft + bounds.w);
      return right > left ? [{...bounds, x: left, w: right - left}] : [];
    });
    const intersects = (a: ReturnType<typeof rect>, b: ReturnType<typeof rect>) =>
      a.x < b.x + b.w && a.x + a.w > b.x && a.y < b.y + b.h && a.y + a.h > b.y;
    for (const [i, target] of rects.entries()) {
      expect(target.y).toBeGreaterThanOrEqual(headingY + 8);
      expect(target.x + target.w).toBeLessThanOrEqual(width - (width < 720 ? 6 : 12) - 44 - 12);
      expect(target.y + target.h).toBeLessThanOrEqual(field.y);
      expect(rects.slice(i + 1).some(other => intersects(other, target))).toBe(false);
      for (const other of document.querySelectorAll<HTMLButtonElement>("[data-work-content]"))
        if (!buttons.includes(other)) expect(intersects(target, rect(other))).toBe(false);
    }
    const footerActions = [rect(firstFooterAction), rect(card("Save"))];
    expect(card("Save").hasAttribute("disabled")).toBe(true);
    for (const action of footerActions) {
      expect(action.y + action.h).toBeLessThanOrEqual(field.y);
      expect(rects.some(target => intersects(action, target))).toBe(false);
    }
    if (width >= 700) {
      expect(footerActions[0]!.y).toBe(footerActions[1]!.y);
      expect(choices()).toEqual(initialCards);
      expect(footerActions[0]!.x).toBeGreaterThan(initialCancel.x);
      expect(footerActions[1]!.x).toBeGreaterThan(initialSave.x);
    }
    fireEvent.click(toggle);
    await waitFor(() => expect(choices()).toEqual(initialCards));
    expect(rect(firstFooterAction)).toEqual(initialCancel);
    mounted.rerender(<Deck pending />);
    expect(screen.queryByRole("button", { name: "Layout feedback options" })).toBeNull();
    if (marked && screen.queryByRole("button", { current: "page" })) expect(rect(current())).toEqual(marked);
    expect(saved).not.toHaveBeenCalled();
  },
);

it("keeps exact conversation text available to readers with a left scrollbar and fixed confirmation action", () => {
  vi.stubGlobal("innerWidth", 320);
  vi.stubGlobal("innerHeight", 620);
  const request = "Use a clear list.\n\n  Preserve both spaces.";
  const reply = "I can show the matching apps in a list. ".repeat(35);
  const confirm = vi.fn();
  function Conversation() {
    const [start, setStart] = useState(0);
    return <Canvas view={{ key: "exchange", heading: "Settings", ask: vi.fn(),
      feedbackActions: [{label: "Like visual", glyph: "like", invoke: vi.fn()}], deck: {
      noun: "Settings", start, selectStart: setStart, conversation: { request, reply },
      choices: { layout: "stack", items: [] }, controls: [{ label: "Generate layout", invoke: confirm }],
    } }} />;
  }
  render(<Conversation />);
  expect(screen.queryByRole("button", { name: "Layout feedback options" })).toBeNull();
  const conversation = screen.getByRole("region", { name: "Conversation" });
  expect(within(conversation).getAllByRole("heading").map(el => el.textContent)).toEqual(["You", "Meli"]);
  expect(conversation.querySelectorAll("p")[0]!.textContent).toBe(request);
  expect(conversation.querySelectorAll("p")[1]!.textContent).toBe(reply);
  const action = rect(card("Generate layout"));
  expect(screen.queryByRole("group", { name: "Page navigation" })).toBeNull();
  const slider = screen.getByRole("scrollbar", {name:"Conversation position"});
  expect(slider.getAttribute("aria-valuenow")).toBe(slider.getAttribute("aria-valuemax"));
  expect(rect(slider).w).toBe(44);
  expect(rect(slider).x).toBeLessThan(action.x);
  fireEvent.keyDown(slider, {key:"Home"});
  expect(slider.getAttribute("aria-valuenow")).toBe("0");
  fireEvent.keyDown(slider, {key:"PageDown"});
  expect(Number(slider.getAttribute("aria-valuenow"))).toBeGreaterThan(22);
  const r = rect(slider);
  Object.assign(slider, {setPointerCapture:vi.fn(),getBoundingClientRect:() => ({
    left:r.x, top:r.y, width:r.w, height:r.h,
  })});
  function scrub(type: string, y: number) {
    const event = Object.assign(new Event(type,{bubbles:true}), {
      pointerId:7,button:0,pointerType:"touch",isPrimary:true,clientX:r.x+22,clientY:y,
    });
    act(() => slider.dispatchEvent(event));
  }
  scrub("pointerdown", r.y);
  expect(slider.getAttribute("aria-valuenow")).toBe("0");
  scrub("pointermove", r.y+r.h-1);
  expect(slider.getAttribute("aria-valuenow")).toBe(slider.getAttribute("aria-valuemax"));
  scrub("pointerup",r.y+r.h-1);
  expect(screen.queryByRole("group", { name: "Page navigation" })).toBeNull();
  expect(rect(card("Generate layout"))).toEqual(action);
  expect(confirm).not.toHaveBeenCalled();
  fireEvent.click(card("Generate layout"));
  expect(confirm).toHaveBeenCalledOnce();
});

it("renders spoken receipt rows speaker-first and keeps non-conversation answer rows intact", () => {
  const ctx = document.createElement("canvas").getContext("2d")!;
  const painted = vi.fn();
  ctx.fillText = painted;
  render(<Canvas view={{
    key: "work", heading: "Your work", receipt: { anchor: "turn-1" }, entries: [
      { title: "Work exchange", kind: "section", anchor: "turn-1" },
      { title: "My  exact request", kind: "utterance", detail: "You", speaker: "You" },
      { title: "First reply.\n  Second line.", kind: "answer", detail: "Meli", speaker: "Meli" },
      { title: "A record property", kind: "answer", detail: "Status" },
    ],
  }} />);
  const positions = new Map(painted.mock.calls.map(([text, , y]) => [text, y]));
  expect(positions.get("You")).toBeLessThan(positions.get("My  exact request"));
  expect(positions.get("My  exact request")).toBeLessThan(positions.get("Meli"));
  expect(positions.get("Meli")).toBeLessThan(positions.get("First reply."));
  expect(positions.get("First reply.")).toBeLessThan(positions.get("  Second line."));
  expect(positions.get("Status")).toBeGreaterThan(positions.get("A record property"));
  expect(screen.getByRole("region", { name: "Meli" }).querySelector("p")!.textContent).toBe("First reply.\n  Second line.");
});


it("keeps the ordinary transcript at its reading position on append and jumps directly to its continuation", () => {
  vi.stubGlobal("innerWidth", 320);
  vi.stubGlobal("innerHeight", 568);
  const links = new Map([["opening", {next:"continued"}], ["continued", {previous:"opening"}]]);
  const position = {};
  const reply = "Reading the original reply. ".repeat(70);
  function receipt(extra = "", submission?: string): CanvasView {
    return { key:"ordinary", heading:"Work", ask:vi.fn(), position,
      receipt:{anchor:"opening",thread:"work",continuations:links,submission},
      entries:[
        {anchor:"opening",kind:"section",title:"Conversation"},
        {speaker:"You",kind:"utterance",title:"What happened?"},
        {speaker:"Meli",kind:"answer",title:reply + extra},
        {anchor:"review",kind:"section",title:"Plan review"},
        {title:"Review this change",action:vi.fn()},
        {anchor:"continued",kind:"section",title:"Conversation"},
        {speaker:"You",kind:"utterance",title:"What happened next?"},
      ]};
  }
  const {rerender} = render(<Canvas view={receipt()}/>);
  const reader = () => screen.getByRole("scrollbar",{name:"Conversation position"});
  const positionOf = () => Number(reader().getAttribute("aria-valuenow"));
  expect(positionOf()).toBe(Number(reader().getAttribute("aria-valuemax")));
  fireEvent.keyDown(reader(),{key:"Home"});
  fireEvent.wheel(reader(),{deltaY:64});
  expect(positionOf()).toBe(64);
  const nextLink = card("Next conversation segment");
  const fixed = rect(nextLink);
  fireEvent.focus(nextLink);
  expect(positionOf()).toBe(64);
  rerender(<Canvas view={receipt(" More incoming text.".repeat(50))}/>);
  expect(positionOf()).toBe(64);
  expect(rect(card("Next conversation segment"))).toEqual(fixed);
  expect(screen.getByRole("region",{name:"Meli"}).textContent).toContain(reply);
  expect(screen.queryByRole("button",{name:/Review this change/})).toBeNull();
  fireEvent.click(card("Next conversation segment"));
  expect(current().getAttribute("aria-label")).toBe("Current group 3 of 3");
  expect(screen.getByRole("region",{name:"You"}).textContent).toContain("What happened next?");
  expect(screen.queryByRole("scrollbar",{name:"Conversation position"})).toBeNull();
  fireEvent.click(card("Previous conversation segment"));
  expect(current().getAttribute("aria-label")).toBe("Current group 1 of 3");
  expect(positionOf()).toBe(64);
  rerender(<Canvas view={receipt(" Explicit new submission.".repeat(50),"new-ask")}/>);
  expect(positionOf()).toBe(Number(reader().getAttribute("aria-valuemax")));
  fireEvent.click(card("Go to group 2 of 3"));
  expect(screen.getByRole("button",{name:/Review this change/})).toBeTruthy();
});

it("announces the current discard review and clears its announcement on return", () => {
  const review = "You have unsaved changes.\n\nAppearance from Light to Dark.";
  const view: CanvasView = { key: "settings", heading: "Settings", deck: {
    ...makeDeck(0), start: 0, selectStart: vi.fn(),
  } };
  const {rerender} = render(<Canvas view={{...view, deck: {
    ...view.deck!, conversation: { messages: [{ speaker: "Meli", text: review }], announcement: review },
  }}}/>);
  expect(screen.getByRole("status").textContent).toContain(review);
  rerender(<Canvas view={view}/>);
  expect(screen.getByRole("status").textContent).not.toContain(review);
});

it("follows the newest generated exchange only when already at the end or explicitly submitted", () => {
  vi.stubGlobal("innerWidth",320);
  vi.stubGlobal("innerHeight",568);
  const transcript = (count:number, submission?:string): CanvasView => ({
    key:"generated",heading:"Settings",ask:vi.fn(), deck:{...makeDeck(0),start:0, selectStart:vi.fn(),
      sourceKey:"ongoing",conversation:{messages:Array.from({length:count},(_,i)=>({
        speaker:i%2?"Meli":"You",text:("Message "+i+" ").repeat(10),
      })),submission}}
  });
  const {rerender} = render(<Canvas view={transcript(8)}/>);
  const reader = screen.getByRole("scrollbar",{name:"Conversation position"});
  const atEnd = () => reader.getAttribute("aria-valuenow") === reader.getAttribute("aria-valuemax");
  expect(atEnd()).toBe(true);
  const initial = Number(reader.getAttribute("aria-valuemax"));
  rerender(<Canvas view={transcript(12)}/>);
  expect(Number(reader.getAttribute("aria-valuemax"))).toBeGreaterThan(initial);
  expect(atEnd()).toBe(true);
  fireEvent.keyDown(reader,{key:"Home"});
  rerender(<Canvas view={transcript(16)}/>);
  expect(reader.getAttribute("aria-valuenow")).toBe("0");
  expect(screen.queryByRole("group", { name:"Page navigation" })).toBeNull();
  expect(frame().rail).toBeUndefined();
  rerender(<Canvas view={transcript(18,"explicit")}/>);
  expect(atEnd()).toBe(true);
});
