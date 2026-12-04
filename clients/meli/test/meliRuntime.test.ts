import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "../src/data";
import { failureRecovery } from "../src/generationRecovery";
import { catalog, ScopedIdentity } from "../src/runtime/access";
import {
  approvalFromRow,
  approvalIsPending,
  bindCall,
  runFromRow,
  sameRow,
} from "../src/runtime/client";
import { Identity, settings } from "../src/runtime/identity";
import { readHistory } from "../src/runtime/history";

const appScope = {
  userId: "v1:identity:user:one",
  apps: [{ id: "fleet", name: "Fleet" }],
  readable: ["app:fleet"],
  accessKey: "grants1",
};
const json = (value: unknown) =>
  new Response(JSON.stringify(value), {
    headers: { "Content-Type": "application/json" },
  });
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  localStorage.clear();
  history.replaceState(null, "", "/");
});

describe("Meli's authenticated transport", () => {
  it("requires cluster-verified actor identity and declared app access", () => {
    expect(catalog(appScope)).toEqual(appScope);
    for (const changes of [
      { userId: "" },
      { accessKey: "" },
      { readable: [3] },
      { apps: [{ name: "Fleet" }] },
    ])
      expect(() => catalog({ ...appScope, ...changes })).toThrow();
    expect(sameRow("one", appScope.userId)).toBe(true);
    expect(sameRow("v1:unrelated:tool:one", appScope.userId)).toBe(false);
  });
  it("admits a refreshed token only while the server still reports the same principal and grants", async () => {
    const identity = new Identity(),
      refresh = vi.spyOn(identity, "refresh").mockResolvedValue("renewed");
    const changed = vi.fn(),
      scoped = new ScopedIdentity(identity, appScope, "initial", changed);
    const read = vi
      .fn()
      .mockResolvedValueOnce(json(appScope))
      .mockResolvedValueOnce(json({ ...appScope, accessKey: "changed" }));
    vi.stubGlobal("fetch", read);
    expect(await scoped.refresh()).toBe("renewed");
    expect(read.mock.calls[0][1].headers.Authorization).toBe("Bearer renewed");
    expect(await scoped.bearer()).toBe("renewed");
    refresh.mockResolvedValue("different");
    expect(await scoped.refresh()).toBeNull();
    expect(changed).toHaveBeenCalledTimes(1);
    scoped.close();
    expect(await scoped.bearer()).toBeNull();
    expect(read).toHaveBeenCalledTimes(2);
  });
  it("makes no work or data request after the scoped credential expires", async () => {
    const read = vi.fn();
    vi.stubGlobal("fetch", read);
    await expect(
      api({ bearer: async () => null, refresh: async () => null })("/utcp"),
    ).rejects.toThrow(/session/);
    expect(read).not.toHaveBeenCalled();
  });
  it("keeps a REST support reference without copying the server's diagnostic", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          JSON.stringify({
            error_id: "ERR-a123ef",
            error: "operator trace from private-device",
            message: "operator trace",
          }),
          { status: 500 },
        ),
      ),
    );
    const request = api({
      bearer: async () => "test",
      refresh: async () => null,
    });
    await expect(request("/meli/history")).rejects.toMatchObject({
      message: "The request failed.",
      errorId: "ERR-a123ef",
    });
  });
  it("requests generated conversation replies for previews and saved history across a token refresh", async () => {
    const request = api({ bearer: async () => "first", refresh: async () => "renewed" });
    const read = vi.fn().mockResolvedValueOnce(new Response(null, {status:401}))
      .mockImplementation(async () => json({}));
    vi.stubGlobal("fetch", read);
    const scene = "/meli/scenes/" + "a".repeat(64);
    await request(scene + "/preview", "POST", {});
    await request(scene + "/session-layouts?surface=apps");
    await request("/meli/history");
    const headers = read.mock.calls.map(([, init]) => init.headers);
    expect(headers.map(h => h["Meli-Layout-Reply"])).toEqual(["generated", "generated", "generated", undefined]);
    expect(headers[1].Authorization).toBe("Bearer renewed");
  });
  it("shares only the signed-in layout budget and keeps other retry deadlines local", async () => {
    const path = "/meli/scenes/" + "0".repeat(64) + "/regenerate";
    const request = api({ bearer: async () => "test", refresh: async () => null });
    for (const code of [undefined, "daily_layout_limit"]) {
      vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ code }), {
        status: 429, headers: { "Retry-After": "90" },
      })));
      await expect(request(path)).rejects.toMatchObject({
        dailyLimit: code === "daily_layout_limit",
        recovery: { kind: "retryAfter" },
      });
    }
    const expired = api({ bearer: async () => null, refresh: async () => null });
    const failure = await expired(path).catch((error) => error);
    expect(failure.status).toBe(401);
    expect(failureRecovery(failure).kind).toBe("none");
  });
  it("consumes independent PKCE pending records exactly once across tabs", async () => {
    const state = "a".repeat(43),
      other = "b".repeat(43),
      verifier = "v".repeat(64);
    Object.defineProperty(navigator, "locks", {
      configurable: true,
      value: { request: (_key: string, callback: () => unknown) => callback() },
    });
    for (const item of [state, other])
      localStorage.setItem(
        "meli.oauth.pending." + item,
        JSON.stringify({ state: item, verifier, at: Date.now() }),
      );
    const read = vi.fn().mockResolvedValue(json({}));
    vi.stubGlobal("fetch", read);
    const callback = "/auth/callback?code=issued&state=" + state;
    history.replaceState(null, "", callback);
    await new Identity().complete();
    expect(location.pathname).toBe("/");
    expect(localStorage.getItem("meli.oauth.pending." + state)).toBeNull();
    expect(localStorage.getItem("meli.oauth.pending." + other)).toBeTruthy();
    expect(JSON.parse(read.mock.calls[0][1].body)).toMatchObject({
      client_id: "memql-meli",
      code_verifier: verifier,
      redirect_uri: location.origin + "/auth/callback",
    });
    history.replaceState(null, "", callback);
    await expect(new Identity().complete()).rejects.toThrow(/expired/);
    expect(read).toHaveBeenCalledTimes(1);
  });
  it("restricts identity and data endpoint configuration to the dedicated registration and same-origin socket", async () => {
    const base = {
      identityUrl: "https://identity.memql.localhost",
      oauthClientId: "memql-meli",
      wsUrl: "/memql/ws",
    };
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);
    fetch.mockResolvedValueOnce(json(base));
    expect(await settings()).toEqual({
      identityUrl: base.identityUrl,
      wsUrl: base.wsUrl,
    });
    for (const changes of [
      { oauthClientId: "memql-os" },
      { wsUrl: "wss://elsewhere.local/memql/ws" },
      { identityUrl: "http://identity.memql.localhost" },
    ]) {
      fetch.mockResolvedValueOnce(json({ ...base, ...changes }));
      await expect(settings()).rejects.toThrow();
    }
  });
});
describe("Meli's named operations and account history", () => {
  it("keeps approval and title semantics on stored data", () => {
    expect(approvalIsPending(approvalFromRow({ status: "waiting" }))).toBe(
      true,
    );
    expect(
      approvalIsPending(
        approvalFromRow({ status: "pending", decision: "approved" }),
      ),
    ).toBe(false);
    expect(
      runFromRow({ title: "Latest", workTitle: "Earlier" }).workTitle,
    ).toBe("Latest");
    expect(
      runFromRow({ classification: { workTitle: "Original" } }).workTitle,
    ).toBe("Original");
    expect(
      bindCall("transcript", { conversationId: 'conversation "A"' }),
    ).toEqual({
      name: "askConversationSnapshot",
      text: 'builtin askConversationSnapshot(conversationId: "conversation \\"A\\"")',
    });
  });
  it("accepts goal-scoped buckets and uses the goal lifecycle classification on every cell", () => {
    const raw = {
      unit: "goal",
      buckets: [{ key: "2026", count: 2, status: 2 }],
      rows: [],
      cursor: "",
    };
    const goal = {
      id: "v1:work:goal:abc",
      kind: "goal",
      name: "Move the release artifact",
      date: "2026-12-03T08:00:00Z",
      context: "Work",
      state: "ready_for_review",
      status: 2,
      run: "v1:work:run:abc",
    };
    expect(readHistory(raw).buckets).toEqual(raw.buckets);
    expect(
      readHistory({ ...raw, buckets: [], rows: [goal] }).rows[0],
    ).toMatchObject(goal);
    expect(() => readHistory({ ...raw, unit: undefined })).toThrow();
    expect(() =>
      readHistory({ ...raw, rows: [{ ...goal, kind: "platform" }] }),
    ).toThrow();
    expect(() =>
      readHistory({ ...raw, rows: [{ ...goal, status: 8 }] }),
    ).toThrow();
    expect(() =>
      readHistory({ ...raw, buckets: [{ key: "2026", count: -1, status: 2 }] }),
    ).toThrow();
  });
});
