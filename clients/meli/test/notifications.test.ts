import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { NoticeInbox } from "../src/notifications";
import { MeliFailure } from "../src/problems";

beforeEach(() => localStorage.clear());
afterEach(() => vi.restoreAllMocks());

it("coalesces repeated workspace reports, preserves the upstream reference and isolates actor scopes", () => {
  const request = vi.fn();
  const inbox = new NoticeInbox("alice/team", request);
  const failure = new MeliFailure("Couldn’t read work.", { error_id: "ERR-a1b2c3" });
  inbox.record(failure, "hive");
  inbox.record(failure, "hive");
  expect(inbox.snapshot()).toHaveLength(1);
  expect(inbox.snapshot()[0]?.errorId).toBe("ERR-a1b2c3");
  expect(request).not.toHaveBeenCalled();
  expect(new NoticeInbox("alice/team", request).snapshot()).toEqual(inbox.snapshot());
  expect(new NoticeInbox("alice/other-team", request).snapshot()).toEqual([]);
  expect(new NoticeInbox("bob/team", request).snapshot()).toEqual([]);
});

it("replays one scoped, idempotent receipt after recovery and never reports reporting errors", async () => {
  const request = vi.fn().mockRejectedValueOnce(new TypeError("offline"))
    .mockResolvedValueOnce({error_id: "ERR-123abc"});
  const inbox = new NoticeInbox("alice/team", request);
  const notice = new MeliFailure("The cluster connection was interrupted.");
  inbox.record(notice, "workspace", "connection");
  inbox.record(notice, "workspace", "connection");
  await vi.waitFor(() => expect(request).toHaveBeenCalledTimes(1));
  expect(inbox.snapshot()[0]?.errorId).toBeUndefined();
  await Promise.resolve();
  inbox.retry();
  await vi.waitFor(() => expect(inbox.snapshot()[0]?.errorId).toBe("ERR-123abc"));
  expect(inbox.snapshot()).toHaveLength(1);
  const [path, method, payload] = request.mock.calls[0]!;
  expect(path).toBe("/meli/incidents");
  expect(method).toBe("POST");
  expect(Object.keys(payload).sort()).toEqual(["area", "at", "delivery", "kind"]);
  expect(request.mock.calls[1]).toEqual(request.mock.calls[0]);
});

it("stops assigning references after the signed-in workspace is disposed", async () => {
  let complete!: (value: unknown) => void;
  const request = vi.fn(() => new Promise<unknown>(resolve => {complete = resolve;}));
  const inbox = new NoticeInbox("alice/team", request);
  const stop = inbox.start();
  inbox.record(new MeliFailure("Request failed."), "apps");
  stop();
  complete({error_id: "ERR-abcdef"});
  await Promise.resolve();
  expect(inbox.snapshot()[0]?.errorId).toBeUndefined();
  expect(new NoticeInbox("bob/team", request).snapshot()).toEqual([]);
});
