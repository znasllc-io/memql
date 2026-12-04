import { expect, it, vi } from "vitest";
import { DailyDirectories } from "../src/dailyDirectory";
import { readHistory } from "../src/runtime/history";
import type { Request } from "../src/data";

const base = { goalId: "id", conversationId: "session", day: "2026-12-03", railVersion: 0 };
const rail = { groups: [{ query: "", start: 0 }, { destination: "workspace", query: "", start: 0 }], active: 1 };

it("orders rapid page changes before reentry and restores the server’s daily directory", async () => {
  let version = 0;
  const request = vi.fn<Request>(async (_url, method, raw) => {
    if (method === "PUT") {
      expect(raw).toEqual({ railVersion: version, rail });
      return { rail, railVersion: ++version };
    }
    return { ...base, railVersion: version, rail: version ? rail : null };
  });
  const daily = new DailyDirectories(request);
  const { directory } = await daily.open("settings");
  const page = { ...directory, searches: rail };
  const first = daily.save(page);
  const second = daily.save(page);
  const reopening = daily.open("settings", "id");
  await Promise.all([first, second]);
  const result = await reopening;
  expect(request.mock.calls.map(([url]) => url)).toEqual(["/meli/settings/work", "/meli/settings/work/id/rail", "/meli/settings/work/id/rail", "/meli/settings/work"]);
  expect(request.mock.calls.at(-1)?.[2]).toMatchObject({ goalId: "id", tz: Intl.DateTimeFormat().resolvedOptions().timeZone });
  expect(result).toMatchObject({ refreshed: false, directory: { type: "settings", receiptId: "session", searches: rail } });
  version++;
  expect((await daily.open("settings", "id")).refreshed).toBe(true);
});

it("keeps a conflicted client from overwriting another tab and recovers on reopen", async () => {
  const request = vi.fn<Request>().mockResolvedValueOnce(base)
    .mockRejectedValueOnce(Object.assign(new Error(), { status: 409 }))
    .mockResolvedValueOnce({ ...base, railVersion: 1, rail });
  const daily = new DailyDirectories(request);
  const { directory } = await daily.open("apps");
  for (let i = 0; i < 2; i++)
    await expect(daily.save({ ...directory, searches: rail })).rejects.toThrow(/another device/);
  expect(request).toHaveBeenCalledTimes(2);
  expect((await daily.open("apps")).refreshed).toBe(true);
});

it("opens only typed directory cells as daily sessions", () => {
  const ordinary = { kind: "goal", id: "ordinary", name: "Settings", date: "2026-12-03T20:00:00Z", status: 0, context: "", state: "succeeded" };
  const rows = readHistory({ unit: "goal", buckets: [], cursor: "", rows: [
    ordinary, { ...ordinary, id: "work", name: "Renamed", surface: "settings" },
  ] }).rows;
  expect(rows.map(r => r.surface)).toEqual([undefined, "settings"]);
});
