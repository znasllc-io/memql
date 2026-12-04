import { expect, it, vi } from "vitest";
import type { CanvasPosition, Place } from "../src/navigation";
import type { MeliClient } from "../src/runtime/client";
import { WorkSessions } from "../src/runtime/workSessions";

it("keeps blank, saved, and in-flight work attached to their own receipts", async () => {
  let loaded!: (value: unknown) => void;
  const read = vi.fn(() => new Promise((resolve) => { loaded = resolve; }));
  const sessions = new WorkSessions({ read } as unknown as MeliClient);
  const position: CanvasPosition = {}, fresh: Place = {type: "session"};
  const key = sessions.key(fresh, position), saved = sessions.open(key);
  const opening = saved.select("example-1");
  const otherKey = sessions.key(fresh, {}), other = sessions.open(otherKey);
  expect(otherKey).not.toBe(key);
  expect(other.getSnapshot().turns).toEqual([]);

  loaded({ rows: [{transcript: {turns: [{
    id: "t1", prompt: "Existing work", answer: "Resolved", state: "done", activity: [],
  }]}}] });
  await opening;
  expect(other.getSnapshot().selectedId).toBeNull();
  expect(sessions.key({type: "session", id: "example-1"}, {})).toBe(key);
  expect(sessions.receipt(key).conversationId).toBe("example-1");
  expect(sessions.receipt(otherKey).conversationId).toBeUndefined();
  expect(sessions.open(sessions.key(fresh, position))).toBe(saved);
  expect(saved.getSnapshot().turns[0]?.prompt).toBe("Existing work");
  expect(read).toHaveBeenCalledTimes(1);
  expect(read.mock.calls[0]).toEqual(["transcript", { conversationId: "example-1" }, expect.anything()]);
  sessions.dispose();
});

it("returns to a pending first prompt without creating another conversation", async () => {
  let complete!: (result: unknown) => void;
  const read = vi.fn((_name: string, _args: unknown, _options: { signal: AbortSignal }) =>
    new Promise(resolve => { complete = resolve; }));
  const sessions = new WorkSessions({ read } as unknown as MeliClient);
  const first = sessions.open("first");
  expect(first.send("Inspect this change", null, "req-1")).toBe(true);
  const second = sessions.open("second");
  expect(second.getSnapshot().turns).toHaveLength(0);
  expect(sessions.open("first").getSnapshot().turns[0]?.prompt).toBe("Inspect this change");
  expect(sessions.open("first").getSnapshot().busy).toBe(true);
  expect(read).toHaveBeenCalledTimes(1);
  const call = read.mock.calls[0]!;
  expect(call[0]).toBe("create");
  expect(call[2].signal.aborted).toBe(false);
  sessions.dispose();
  expect(call[2].signal.aborted).toBe(true);
  complete({rows: [{id: "conversation-1"}]});
  await Promise.resolve();
});
