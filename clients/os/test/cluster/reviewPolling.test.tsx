import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ReviewPollingControls, readReviewPolling, type PollingQuery, type ReviewPollingStatus } from "../../src/apps/cluster/automations/ReviewPolling";
import { AutomationsSection } from "../../src/apps/cluster/automations/AutomationsSection";
import { installSeededAccess } from "../seededAccess";

const h = vi.hoisted(() => ({ connection: null as unknown }));
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => h.connection }));

const normal: ReviewPollingStatus = { mayManage: true, defaultIntervalMinutes: 15, intervalMinutes: 15, overrideActive: false, overrideIntervalMinutes: 0, startedAt: "", expiresAt: "", lastStartedAt: "", nextEligibleAt: "", serverNow: "2000-01-01T12:00:00Z" };
const active: ReviewPollingStatus = { ...normal, intervalMinutes: 3, overrideIntervalMinutes: 3, overrideActive: true, startedAt: normal.serverNow, expiresAt: "2000-01-01T17:00:00Z" };
const result = (row: ReviewPollingStatus) => ({ rows: () => [row] });
function fixture(initial = normal) {
  let report = { ...initial };
  const execute = vi.fn(async (name: string, _call: string, _options?: unknown) => {
    if (name === "reviewsStartPollingOverride") report = { ...active };
    if (name === "reviewsCancelPollingOverride") report = { ...normal };
    return result(report);
  });
  return { execute, query: { executeNamed: execute } as unknown as PollingQuery, set: (next: ReviewPollingStatus) => { report = next; } };
}
beforeEach(() => { h.connection = null; installSeededAccess("owner"); });
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); });

describe("review invitation polling", () => {
  it("starts a bounded test with exact whole-minute arguments and blocks duplicate submits", async () => {
    const f = fixture();
    let finish!: (value: ReturnType<typeof result>) => void;
    f.execute.mockImplementation(async (name) => name === "reviewsStartPollingOverride" ? new Promise(resolve => { finish = resolve; }) : result(normal));
    render(<ReviewPollingControls query={f.query} />);
    fireEvent.change(await screen.findByRole("textbox", { name: "Test interval in minutes" }), { target: { value: "3" } });
    fireEvent.change(screen.getByRole("textbox", { name: "Test duration in minutes" }), { target: { value: "1" } });
    const start = screen.getByRole("button", { name: "Start test" });
    fireEvent.click(start); fireEvent.click(start);
    expect(f.execute.mock.calls.filter(call => call[0] === "reviewsStartPollingOverride")).toEqual([["reviewsStartPollingOverride", "builtin reviewsStartPollingOverride(intervalMinutes: 3, durationMinutes: 1)"]]);
    await act(async () => { finish(result(active)); });
  });

  it.each([["0", "300"], ["15", "300"], ["1.5", "300"], ["1", "0"], ["1", "1441"], ["1", "1.5"]])("rejects interval %s and duration %s before a write", async (interval, duration) => {
    const f = fixture(); render(<ReviewPollingControls query={f.query} />);
    fireEvent.change(await screen.findByRole("textbox", { name: "Test interval in minutes" }), { target: { value: interval } });
    fireEvent.change(screen.getByRole("textbox", { name: "Test duration in minutes" }), { target: { value: duration } });
    expect(screen.queryByRole("button", { name: "Start test" })).toBeNull();
    expect(f.execute.mock.calls.every(call => call[0] === "reviewsPollingStatus")).toBe(true);
  });

  it("cancels immediately through the server and moves focus to the confirmed result", async () => {
    const f = fixture(active); render(<ReviewPollingControls query={f.query} />);
    const cancel = await screen.findByRole("button", { name: "Cancel test and restore 15 minutes" });
    cancel.focus(); fireEvent.click(cancel);
    expect(await screen.findByText("Checks every 15 minutes.")).toBeTruthy();
    expect(f.execute.mock.calls.some(call => call[1] === "builtin reviewsCancelPollingOverride()")).toBe(true);
    expect(screen.queryByRole("button", { name: /Cancel test/ })).toBeNull();
    expect(document.activeElement?.textContent).toBe("Checks every 15 minutes.");
    expect(screen.getByText("Test cancelled")).toBeTruthy();
  });

  it("keeps server authority across browser clock skew and then shows server-confirmed expiry", async () => {
    const f = fixture(active); render(<ReviewPollingControls query={f.query} />);
    expect(await screen.findByText("Checks every 3 minutes.")).toBeTruthy();
    // All fixture dates predate the browser clock: an open tab cannot expire it.
    expect(screen.getByRole("button", { name: /Cancel test/ })).toBeTruthy();
    f.set({ ...active, intervalMinutes: 15, overrideActive: false, overrideIntervalMinutes: 0, serverNow: active.expiresAt });
    fireEvent.focus(window);
    expect(await screen.findByText("Test expired")).toBeTruthy();
    expect(screen.getByText("Checks every 15 minutes.")).toBeTruthy();
    expect(f.execute.mock.calls.every(call => call[0] === "reviewsPollingStatus")).toBe(true);
  });

  it("does not label another operator's later expired test as our earlier cancellation", async () => {
    const f = fixture(active); render(<ReviewPollingControls query={f.query} />);
    fireEvent.click(await screen.findByRole("button", { name: /Cancel test/ }));
    expect(await screen.findByText("Test cancelled")).toBeTruthy();
    await waitFor(() => expect(f.execute).toHaveBeenCalledTimes(3));
    const clock = vi.spyOn(Date, "now").mockReturnValue(2_000_000);
    f.set({ ...active });
    fireEvent.focus(window);
    expect(await screen.findByText("Test active")).toBeTruthy();
    clock.mockReturnValue(2_002_000);
    f.set({ ...active, intervalMinutes: 15, overrideActive: false, overrideIntervalMinutes: 0, serverNow: active.expiresAt });
    fireEvent.focus(window);
    expect(await screen.findByText("Test expired")).toBeTruthy();
    expect(screen.queryByText("Test cancelled")).toBeNull();
    expect(screen.getByText("Checks every 15 minutes.")).toBeTruthy();
  });

  it("preserves an unfinished draft through status refresh and a refused start", async () => {
    const f = fixture(); render(<ReviewPollingControls query={f.query} />);
    const input = await screen.findByRole("textbox", { name: "Test duration in minutes" }) as HTMLInputElement;
    fireEvent.change(input, { target: { value: "1440" } });
    fireEvent.focus(window);
    await waitFor(() => expect(f.execute).toHaveBeenCalledTimes(2));
    expect(input.value).toBe("1440");
    f.execute.mockImplementation(async name => { if (name === "reviewsStartPollingOverride") throw new Error("reviews: operator permission required"); return result(normal); });
    fireEvent.click(screen.getByRole("button", { name: "Start test" }));
    expect(await screen.findByText(/operator permission required/)).toBeTruthy();
    expect(input.value).toBe("1440");
    expect(screen.getByText("Checks every 15 minutes.")).toBeTruthy();
  });

  it("shows refusal and retry without exposing a form before an authorized read", async () => {
    const f = fixture(); f.execute.mockRejectedValueOnce(new Error("Only cluster operators can change polling."));
    render(<ReviewPollingControls query={f.query} />);
    fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
    expect(screen.queryByRole("textbox")).toBeNull();
    expect(await screen.findByRole("textbox", { name: "Test interval in minutes" })).toBeTruthy();
  });

  it("does not let a previous connection's pending write populate its replacement", async () => {
    const old = fixture(); const fresh = fixture();
    let finish!: (value: ReturnType<typeof result>) => void;
    old.execute.mockImplementation(async name => name === "reviewsStartPollingOverride" ? new Promise(resolve => { finish = resolve; }) : result(normal));
    const view = render(<ReviewPollingControls query={old.query} />);
    fireEvent.click(await screen.findByRole("button", { name: "Start test" }));
    view.rerender(<ReviewPollingControls query={fresh.query} />);
    await waitFor(() => expect(fresh.execute).toHaveBeenCalledTimes(1));
    await act(async () => { finish(result(active)); });
    expect(screen.getByText("Checks every 15 minutes.")).toBeTruthy();
    expect(screen.queryByText("Checks every 3 minutes.")).toBeNull();
    expect(old.execute).toHaveBeenCalledTimes(2);
  });

  it("does not let a stale status reply undo confirmed cancellation", async () => {
    const f = fixture(active);
    let stale!: (value: ReturnType<typeof result>) => void;
    render(<ReviewPollingControls query={f.query} />);
    await screen.findByText("Checks every 3 minutes.");
    f.execute.mockImplementationOnce(async () => new Promise(resolve => { stale = resolve; }));
    fireEvent.focus(window);
    await waitFor(() => expect(f.execute).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole("button", { name: /Cancel test/ }));
    await screen.findByText("Checks every 15 minutes.");
    await act(async () => { stale(result(active)); });
    expect(screen.getByText("Checks every 15 minutes.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Cancel test/ })).toBeNull();
  });

  it("rereads the server after a lost start response without repeating the write", async () => {
    const f = fixture();
    f.execute.mockImplementation(async name => {
      if (name === "reviewsStartPollingOverride") { f.execute.mockImplementation(async () => result(active)); throw new Error("Connection interrupted."); }
      return result(normal);
    });
    render(<ReviewPollingControls query={f.query} />);
    fireEvent.click(await screen.findByRole("button", { name: "Start test" }));
    expect(await screen.findByText("Checks every 3 minutes.")).toBeTruthy();
    expect(screen.getByText(/Connection interrupted/)).toBeTruthy();
    expect(f.execute.mock.calls.filter(call => call[0] === "reviewsStartPollingOverride")).toHaveLength(1);
    expect(screen.getByRole("button", { name: /Cancel test/ })).toBeTruthy();
  });

  it("keeps cancellation available when a refused cancellation leaves the test active", async () => {
    const f = fixture(active);
    f.execute.mockImplementation(async name => { if (name === "reviewsCancelPollingOverride") throw new Error("Settings write unavailable."); return result(active); });
    render(<ReviewPollingControls query={f.query} />);
    fireEvent.click(await screen.findByRole("button", { name: /Cancel test/ }));
    expect(await screen.findByText(/Settings write unavailable/)).toBeTruthy();
    expect(screen.getByText("Checks every 3 minutes.")).toBeTruthy();
    expect(screen.getByRole("button", { name: /Cancel test/ }).hasAttribute("disabled")).toBe(false);
  });

  it("requires the loaded gated builtin and cluster entry capability", async () => {
    const f = fixture();
    const row = { name: "fyloAskBuyersForReviews", stratum: 0, writes: [], publishes: [], edgesOut: [], opaque: ["builtin reviewsSendDueRequests"] };
    h.connection = { query: { ...f.query, automationGraph: async () => ({ rows: () => [row] }), automationLoopStops: async () => ({ rows: () => [] }) } };
    const view = render(<AutomationsSection />);
    fireEvent.click(await screen.findByRole("button", { name: row.name }));
    expect(screen.queryByRole("region", { name: "Invitation polling" })).toBeNull();
    expect(f.execute).not.toHaveBeenCalled();
    view.unmount();
    row.opaque = ["builtin reviewsPollDueRequests"];
    installSeededAccess("reader");
    render(<AutomationsSection />);
    fireEvent.click(await screen.findByRole("button", { name: row.name }));
    expect(f.execute).not.toHaveBeenCalled();
  });

  it("refuses incomplete status instead of inventing a normal interval", () => {
    expect(() => readReviewPolling({})).toThrow("incomplete");
    expect(() => readReviewPolling({ ...active, expiresAt: "" })).toThrow("incomplete");
    expect(() => readReviewPolling({ ...normal, intervalMinutes: 1 })).toThrow("incomplete");
  });
});
