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
  const phases: number[] = [],
    directions: number[] = [];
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
    uniform1f: (key: string, v: number) => {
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
    deck: { revision, page, box: { x: 40, y: 190, w: 820, h: 360 } },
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
  expect(uploads).toHaveBeenCalledTimes(2);
  engine.draw(frame(0), source);
  tick(120);
  expect(directions.at(-1)).toBe(-1);
  engine.draw(frame(0, 2), source);
  tick(125);
  expect(phases.at(-1)).toBe(-1);
  expect(engine.isDeckTurning()).toBe(false);
  expect(dispose).toHaveBeenCalledOnce();
  media.matches = true;
  engine.draw(frame(1, 2), source);
  tick(135);
  expect(phases.at(-1)).toBe(-1);
  expect(callbacks.size).toBe(0);
  media.matches = false;
  engine.draw(frame(2, 2), source);
  tick(150);
  tick(490);
  expect(phases.at(-1)).toBe(-1);
  expect(callbacks.size).toBe(0);
  engine.dispose();
});
