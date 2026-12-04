import { webcrypto } from "node:crypto";
import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { CanvasView } from "../src/Canvas";
import type { Request } from "../src/data";
import { Operation } from "../src/Operation";
import { toolsOf, type Scene, type Tool } from "../src/scene";

let canvas: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => { canvas = view; return null; },
}));
beforeEach(() => vi.stubGlobal("crypto", webcrypto));
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

function tool(name: string, kind: string, label: string, schema: object): Tool {
  return toolsOf({ tools: [{
    name, x_memql: { app: "settings", kind, label }, description: "Manage your connections.",
    inputs: { type: "object", properties: { request: schema }, required: ["request"] },
  }] })[0]!;
}
const connections = tool("externalConnectionsMine", "query", "Your external connections", { type: "object" });
const disconnect = tool("disconnectExternalConnection", "mutation", "Disconnect an external connection", {
  type: "object", properties: { connectionId: { type: "string" } }, required: ["connectionId"],
});
function props(tool: Tool, request: Request) {
  return { tool, request, view: { key: "operation", heading: "", position: {} },
    open: vi.fn(), submit: vi.fn().mockResolvedValue(undefined), authorityKey: "authorized-a" };
}

it("opens the authorized no-args read inside its own group and restores the same rows and page on return", async () => {
  const path = "/utcp/tools/externalConnectionsMine";
  const rows = [{ name: "Service One" }, { name: "Service Two" }];
  const request = vi.fn<Request>(async (url) => url === path ? rows : {});
  const input = props(connections, request);
  const first = render(<Operation {...input} />);
  await waitFor(() => expect(canvas.subtitle).toBe("2 records"));
  expect(canvas.heading).toBe("Your external connections");
  const records = canvas.deck!.sections!.find((s) => "choices" in s && s.noun === "Records")!;
  if (!("choices" in records)) throw Error("Expected a record list");
  expect(records.choices.items.map((row) => row.title)).toEqual(["Service One", "Service Two"]);
  act(() => records.choices.items[1]!.action!());
  expect(input.open).toHaveBeenCalledWith(expect.objectContaining({
    type: "result", app: "settings", tool: connections.name, data: rows[1],
  }));
  act(() => canvas.deck!.selectStart(1));
  first.unmount();
  render(<Operation {...input} />);
  await waitFor(() => expect(canvas.deck!.start).toBe(1));
  expect(request.mock.calls.filter(([url]) => url === path)).toEqual([[path, "POST", {}, expect.any(AbortSignal)]]);
  expect(request.mock.calls.some(([url]) => url.endsWith("/regenerate"))).toBe(false);
  expect(input.submit).not.toHaveBeenCalled();
});

it("discards a late revoked read and shows an explicit empty result for the new authority", async () => {
  const pending: ((data: unknown) => void)[] = [];
  const request = vi.fn<Request>(() => new Promise((done) => pending.push(done)));
  const input = props(connections, request);
  const visit = render(<Operation {...input} />);
  expect(request).toHaveBeenCalledTimes(1);
  visit.rerender(<Operation {...input} authorityKey="authorized-b" />);
  expect(request.mock.calls[0]![3]!.aborted).toBe(true);
  await act(async () => pending[0]!([{ name: "Previous user's row" }]));
  expect(JSON.stringify(canvas)).not.toContain("Previous user's row");
  await act(async () => pending[1]!([]));
  expect(canvas.heading).toBe("Your external connections");
  expect(canvas.subtitle).toBe("No records found.");
  expect(request).toHaveBeenCalledTimes(2);
});

it("lets a failed read retry transport errors inside its group and respects access refusals", async () => {
  const request = vi.fn<Request>()
    .mockRejectedValueOnce(new TypeError("offline"))
    .mockRejectedValueOnce(Object.assign(new Error("access"), { status: 403 }));
  const input = props(connections, request);
  render(<Operation {...input} />);
  await waitFor(() => expect(canvas.deck!.controls.map((a) => a.label)).toEqual(["Try again"]));
  expect(request).toHaveBeenCalledTimes(1);
  await act(async () => canvas.deck!.controls[0]!.invoke());
  expect(canvas.deck!.controls).toEqual([]);
  expect(input.open).not.toHaveBeenCalled();
  expect(request).toHaveBeenCalledTimes(2);
});

it("preserves a mutation form on the rail and only submits validated fields to the planning harness", async () => {
  const request = vi.fn<Request>();
  const input = props(disconnect, request);
  const first = render(<Operation {...input} />);
  expect(canvas.heading).toBe("Disconnect an external connection");
  expect(canvas.deck!.controls.map((a) => a.label)).toEqual(["Plan with agent"]);
  expect(canvas.deck!.choices.items[0]!.title).toBe("Connection ID · required");
  expect(canvas.deck!.controls[0]!.disabled).toBe(true);
  await act(async () => canvas.deck!.controls[0]!.invoke());
  expect(input.submit).not.toHaveBeenCalled();
  act(() => canvas.deck!.choices.items[0]!.action!());
  expect(first.getByRole("dialog", { name: "Edit Connection ID" })).toBeTruthy();
  expect(first.getByRole("textbox").getAttribute("aria-required")).toBe("true");
  fireEvent.change(first.getByRole("textbox"), { target: { value: "   " } });
  expect(canvas.deck!.controls[0]!.disabled).toBe(true);
  fireEvent.change(first.getByRole("textbox"), { target: { value: "fixture-connection" } });
  expect(canvas.deck!.controls[0]!.disabled).toBe(false);
  fireEvent.click(first.getByText("Done"));
  expect(input.submit).not.toHaveBeenCalled();
  first.unmount();
  const restored = render(<Operation {...input} />);
  expect(canvas.deck!.choices.items[0]!.detail).toBe("fixture-connection");
  await act(async () => {
    const plan = canvas.deck!.controls[0]!;
    plan.invoke();
    plan.invoke();
  });
  expect(input.submit.mock.calls).toEqual([[{ connectionId: "fixture-connection" }]]);
  expect(request.mock.calls.every(([path]) => path.startsWith("/meli/scenes/") && !path.endsWith("/regenerate"))).toBe(true);
  const previousPlan = canvas.deck!.controls[0]!;
  restored.rerender(<Operation {...input} authorityKey="new-grant" />);
  expect(canvas.deck!.choices.items[0]!.detail).toBe("Set value");
  await act(async () => previousPlan.invoke());
  expect(input.submit).toHaveBeenCalledTimes(1);
});

it("keeps optional read inputs editable and never auto-runs freeform queries or zero-input mutations", () => {
  const request = vi.fn<Request>();
  const input = props(connections, request);
  const optional = { ...connections, input: { type: "object", properties: { provider: { type: "string" } } } };
  const visit = render(<Operation {...input} tool={optional} />);
  expect(canvas.deck!.choices.items.map((i) => i.id)).toEqual(["provider"]);
  expect(canvas.deck!.controls.map((a) => a.label)).toEqual(["Read from cluster"]);
  visit.rerender(<Operation {...input} tool={{ ...connections, input: { type: "object", additionalProperties: true } }} />);
  expect(canvas.deck!.choices.items.map((i) => i.id)).toEqual(["request"]);
  visit.rerender(<Operation {...input} tool={{ ...disconnect, input: { type: "object", additionalProperties: false } }} />);
  expect(canvas.deck!.controls.map((a) => a.label)).toEqual(["Plan with agent"]);
  expect(request.mock.calls.every(([path]) => path.startsWith("/meli/scenes/") && !path.endsWith("/regenerate"))).toBe(true);
  expect(input.submit).not.toHaveBeenCalled();
});


it("uses the authored field title and rechecks required read arguments at submission", async () => {
  const query = { ...connections, input: { required: ["providerId"],
    properties: { providerId: { type: "string", title: "Service account" } } } };
  const input = props(query, vi.fn<Request>());
  const mounted = render(<Operation {...input} />);
  expect(canvas.deck!.choices.items[0]!.title).toBe("Service account · required");
  expect(canvas.deck!.controls[0]).toMatchObject({ label: "Read from cluster", disabled: true });
  act(() => canvas.deck!.choices.items[0]!.action!());
  const textbox = mounted.getByRole("textbox", { name: "Service account · required" });
  fireEvent.change(textbox, { target: { value: "one" } });
  const enabled = canvas.deck!.controls[0]!;
  expect(enabled.disabled).toBe(false);
  fireEvent.change(textbox, { target: { value: "" } });
  await act(async () => enabled.invoke());
  expect(canvas.deck!.controls[0]!.disabled).toBe(true);
  expect(input.submit).not.toHaveBeenCalled();
});


it("keeps field values local and all form actions available after favoriting and regenerating a layout", async () => {
  const tool = { ...disconnect, input: {
    required: ["connectionId"], properties: { connectionId: { type: "string" }, reason: { type: "string" } },
  } };
  const mock = vi.fn<Request>(async (path, method, body) => {
    const pref = body as { scene: Scene; context?: { view: string } };
    if (path.endsWith("/regenerate")) {
      expect(pref.context?.view).toBe("Disconnect an external connection");
      return { scene: { ...pref.scene, parts: [{ type: "records", fields: ["name"] }] } };
    }
    if (method === "PUT") return { scene: pref.scene, starred: pref.scene };
    return {};
  });
  const input = props(tool, mock);
  const ui = render(<Operation {...input} />);
  const field = (id: string) => canvas.deck!.choices.items.find((item) => item.id === id)!;
  const feedback = (glyph: string) => canvas.feedbackActions!.find((action) => action.glyph === glyph)!;
  await waitFor(() => expect(feedback("star").pressed).toBe(true));
  expect(canvas.deck!.choices.layout).toBe("grid");
  act(() => field("connectionId").action!());
  fireEvent.change(ui.getByRole("textbox"), { target: { value: "private-connection-id" } });
  fireEvent.click(ui.getByText("Done"));
  await act(async () => feedback("star").invoke());
  await waitFor(() => expect(feedback("star").pressed).toBe(false));
  await act(async () => feedback("star").invoke());
  await waitFor(() => expect(feedback("star").pressed).toBe(true));
  act(() => feedback("regenerate").invoke());
  await act(async () => canvas.command!.submit("Give me a different view"));
  expect(canvas.deck!.choices.layout).toBe("stack");
  expect(canvas.deck!.choices.items.map((item) => item.id)).toEqual(["connectionId", "reason"]);
  expect(field("connectionId").detail).toBe("private-connection-id");
  act(() => field("reason").action!());
  fireEvent.change(ui.getByRole("textbox"), { target: { value: "private-reason" } });
  fireEvent.click(ui.getByText("Done"));
  expect(canvas.deck!.controls.map((action) => action.label)).toEqual(["Plan with agent"]);
  await act(async () => canvas.deck!.controls[0]!.invoke());
  expect(input.submit.mock.calls).toEqual([[{ connectionId: "private-connection-id", reason: "private-reason" }]]);
  expect(mock.mock.calls.every(([url]) => url.startsWith("/meli/scenes/"))).toBe(true);
  expect(mock.mock.calls.filter(([url]) => url.endsWith("/regenerate"))).toHaveLength(1);
  expect(JSON.stringify(mock.mock.calls)).not.toMatch(/private-connection-id|private-reason/);
});
