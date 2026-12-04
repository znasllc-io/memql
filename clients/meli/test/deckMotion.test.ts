import { afterEach, expect, it, vi } from "vitest";
import { graphics, type Frame } from "../src/graphics.js";

vi.mock("../src/hiveSurface.js", () => ({
  hiveSurface: () => ({ draw() {}, upload() {}, dispose() {} }),
}));

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("retains an outgoing atlas for a discrete page turn and releases it on reduced motion or a new source", () => {
  let now = 0;
  let sequence = 0;
  const callbacks = new Map<number, FrameRequestCallback>();
  vi.stubGlobal("requestAnimationFrame", (fn: FrameRequestCallback) => {
    callbacks.set(++sequence, fn);
    return sequence;
  });
  vi.stubGlobal("cancelAnimationFrame", (id: number) => callbacks.delete(id));
  vi.spyOn(performance, "now").mockImplementation(() => now);
  const media = {
    matches: false,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
  };
  vi.stubGlobal("matchMedia", () => media);
  const oldHeights: number[] = [], phases: number[] = [],
    directions: number[] = [],
    cursors: number[] = [];
  const uploads = vi.fn(),
    dispose = vi.fn();
  const target: Record<string, unknown> = {
    getContextAttributes: () => ({ depth: true }),
    getParameter: (n: string) =>
      n === "MAX_VIEWPORT_DIMS" ? [4096, 4096] : 4096,
    getUniformLocation: (_: unknown, n: string) => n,
    getShaderParameter: () => true,
    getProgramParameter: () => true,
    createShader: () => ({}),
    createProgram: () => ({}),
    createTexture: () => ({}),
    deleteTexture: dispose,
    texImage2D: uploads,
    uniform2f: (key: string, value: number) => {
      if (key === "railPages") cursors.push(value);
    },
    uniform1f: (key: string, v: number) => {
      if (key === "oldCanvasHeight") oldHeights.push(v);
      if (key === "deckPhase") phases.push(v);
      if (key === "deckDirection") directions.push(v);
    },
  };
  const gl = new Proxy(target, {
    get: (o, k: string) => o[k] ?? (k === k.toUpperCase() ? k : () => {}),
  });
  const canvas = document.createElement("canvas");
  vi.spyOn(canvas, "getContext").mockImplementation(
    (() => gl) as typeof canvas.getContext,
  );
  const engine = graphics(canvas);
  const source = document.createElement("canvas");
  const frame = (page: number, revision = 1): Frame => ({
    key: "apps",
    width: 960,
    height: 720,
    night: false,
    activity: 0,
    agentX: 50,
    camera: { centerX: 480, centerY: 400, scale: 1 },
    terrain: [],
    angle: 0,
    orbit: false,
    deck: { revision, page, box: { x: 40, y: 190, w: 820, h: 360 },
      rail: { x: 918, y: 370, step: 44, neighbors: 2, active: page, count: 5, ink: "#272322" } },
  });
  function tick(time: number) {
    now = time;
    const pending = [...callbacks.values()];
    callbacks.clear();
    pending.forEach((fn) => fn(time));
  }
  engine.draw(frame(0), source);
  tick(0);
  expect(phases.at(-1)).toBe(-1);
  engine.draw(frame(1), source);
  expect(engine.isDeckTurning()).toBe(true);
  tick(5);
  tick(105);
  expect(phases.at(-1)).toBeCloseTo(100 / 320);
  expect(directions.at(-1)).toBe(1);
  const t = 100 / 320;
  const interrupted = t * t * (3 - 2 * t);
  expect(cursors.at(-1)).toBeCloseTo(interrupted);
  expect(uploads).toHaveBeenCalledTimes(2);
  engine.draw(frame(0), source);
  tick(120);
  expect(cursors.at(-1)).toBeCloseTo(interrupted);
  expect(directions.at(-1)).toBe(-1);
  engine.draw(frame(0, 2), source);
  tick(125);
  expect(phases.at(-1)).toBe(-1);
  expect(engine.isDeckTurning()).toBe(false);
  expect(dispose).toHaveBeenCalledOnce();
  media.matches = true;
  engine.draw(frame(1, 2), source);
  tick(135);
  expect(cursors.at(-1)).toBe(1);
  expect(phases.at(-1)).toBe(-1);
  expect(callbacks.size).toBe(0);
  media.matches = false;
  engine.draw(frame(2, 2), source);
  tick(150);
  tick(490);
  expect(phases.at(-1)).toBe(-1);
  expect(callbacks.size).toBe(0);
  const scoped = (
    group: string,
    revision: number,
    authority = "owner",
    turn?: NonNullable<Frame["deck"]>["trail"],
  ) => {
    const f = frame(0, revision);
    f.deck!.trail = turn ?? { group, workspace: "directory", authority };
    return f;
  };
  const directory = scoped("catalog", 10);
  engine.draw(directory, source);
  tick(510);
  engine.draw(
    { ...directory, deck: { ...directory.deck!, suspended: true } },
    source,
  );
  tick(521);
  const query = scoped("fleet", 11);
  query.deck!.trail!.turn = {
    serial: 1,
    from: "catalog",
    to: "fleet",
    direction: "forward",
  };
  query.deck!.box = { ...query.deck!.box, h: 240 };
  engine.draw(query, source);
  expect(engine.isDeckTurning()).toBe(true);
  tick(531);
  expect(phases.at(-1)).toBe(0);
  expect(directions.at(-1)).toBe(1);
  const returned = scoped("catalog", 12);
  returned.deck!.trail!.turn = {
    serial: 2,
    from: "fleet",
    to: "catalog",
    direction: "backward",
  };
  engine.draw(returned, source);
  tick(543);
  expect(directions.at(-1)).toBe(-1);
  const revoked = scoped("catalog", 12, "reader");
  engine.draw(revoked, source);
  expect(engine.isDeckTurning()).toBe(false);
  tick(551);
  expect(phases.at(-1)).toBe(-1);
  query.deck!.trail!.turn = {
    serial: 3,
    from: "catalog",
    to: "fleet",
    direction: "forward",
  };
  engine.draw(query, source);
  tick(565);
  expect(phases.at(-1)).toBe(-1);
  // The first proposal briefly has no actions. Its fast preview adds the
  // confirmation footer before the outgoing settings sheet is offscreen.
  const settings = scoped("settings", 20);
  settings.deck!.suspended = true;
  settings.deck!.rail = undefined;
  engine.draw(settings, source);
  tick(600);
  const proposal = scoped("proposal", 21);
  proposal.deck!.rail!.active = 1;
  proposal.deck!.trail!.turn = {
    serial: 4, from: "settings", to: "proposal", allowLayoutChange: true, direction: "forward",
  };
  engine.draw(proposal, source);
  tick(610);
  const ready = { ...proposal, deck: { ...proposal.deck!, box: { ...proposal.deck!.box, h: 307 } } };
  engine.draw(ready, source);
  expect(engine.isDeckTurning()).toBe(true);
  tick(626);
  expect(phases.at(-1)).toBeCloseTo(16/320);
  // Dismissing the software keyboard changes the viewport, header and footer
  // geometry. Sample the source sheet in its original CSS pixel coordinates.
  const expanded = { ...ready, height: 920, deck: { ...ready.deck, box: { ...ready.deck.box, y: 208, h: 501 } } };
  engine.draw(expanded, source);
  tick(770);
  expect(oldHeights.at(-1)).toBe(settings.height);
  expect(phases.at(-1)).toBeCloseTo(.5);
  expect(cursors.at(-1)).toBeCloseTo(.5);
  tick(940);
  expect(phases.at(-1)).toBe(-1);

  // Another message changes this same stop's height without creating a turn.
  engine.draw(proposal, source);
  tick(950);
  engine.draw(ready, source);
  tick(960);
  expect(phases.at(-1)).toBe(-1);
  expect(engine.isDeckTurning()).toBe(false);
  engine.dispose();
});
