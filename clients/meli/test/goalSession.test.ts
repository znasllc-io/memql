import { describe, expect, it, vi } from "vitest";
import type { Connection } from "@znasllc-io/memql-sdk-core/transport";
import { MeliClient } from "../src/runtime/client";
import {
  ConversationSession,
  type Question,
} from "../src/runtime/conversation";
import type { Data } from "../src/scene";

function harness() {
  const streams = new Map<string, (frame: unknown) => void>();
  const asks: {
    requestId: string;
    conversationId: string;
    provider?: string;
    messages: { content: string }[];
  }[] = [];
  const executed: { name: string; text: string }[] = [];
  let turns: Data[] = [],
    retry: Data = {},
    receipt: Data = { id: "ask-1" },
    decision: Data = { approvalId: "q1", decision: "answered" };
  const dispatcher = {
    registerStream: (id: string, receive: (frame: unknown) => void) => {
      streams.set(id, receive);
      return () => streams.delete(id);
    },
    send: (frame: { aiChat?: (typeof asks)[number] }) => {
      if (frame.aiChat) asks.push(frame.aiChat);
    },
  };
  const connection = {
    dispatcher,
    query: {
      executeNamed: async (name: string, text: string) => {
        executed.push({ name, text });
        const payload =
          name === "createAskConversation"
            ? [{ id: "ask-1" }]
            : name === "retryWorkPlanning"
              ? [retry]
            : name === "askConversationSnapshot"
              ? [{ payload: { transcript: { turns } } }]
              : name === "askWorkConversation"
                ? [receipt]
                : name === "decideApproval"
                  ? [decision]
                  : [];
        return { rows: () => payload, meta: () => ({}) };
      },
    },
  };
  const session = new ConversationSession(
    new MeliClient(connection as unknown as Connection),
  );
  async function open(prompt: string, provider?: string) {
    expect(session.send(prompt, "Fleet", undefined, undefined, provider)).toBe(true);
    await vi.waitFor(() =>
      expect(asks.at(-1)?.messages[0]?.content).toBe(prompt),
    );
    const request = asks.at(-1)!;
    return {
      request,
      frame: (frame: unknown) => streams.get(request.requestId)?.(frame),
    };
  }
  async function idle() {
    await vi.waitFor(() => expect(session.getSnapshot().busy).toBe(false));
    await new Promise((resolve) => setTimeout(resolve, 0));
  }
  return {
    session,
    setRetry: (value: Data) => { retry = value; },
    asks,
    executed,
    open,
    idle,
    setTurns: (v: Data[]) => {
      turns = v;
    },
    setReceipt: (v: Data) => {
      receipt = v;
    },
    setDecision: (v: Data) => {
      decision = v;
    },
  };
}
describe("Meli's signed-in goal protocol", () => {
  it("pins a Fleet app for one request and returns to automatic routing", async () => {
    const h = harness();
    const selected = await h.open("Count my machines", "app:codex");
    expect(selected.request.provider).toBe("app:codex");
    selected.frame({ aiChatResult: { message: { content: "Done." } } });
    await h.idle();
    const next = await h.open("Check the platform");
    expect(next.request.provider).toBeUndefined();
    next.frame({ aiChatResult: { message: { content: "Done." } } });
    await h.idle();
  });
  it("retries an eligible failed plan on its original conversation and validates its lineage", async () => {
    const h = harness();
    const original = { id: "turn", state: "error", runId: "old", goalId: "goal", canRetryPlanning: true,
      prompt: "Count my machines", activity: [] };
    h.setTurns([original]);
    await h.session.select("ask-1");
    h.setRetry({ goalId: "another-goal", sourceRunId: "old", runId: "next" });
    await h.session.retryPlanning(h.session.getSnapshot().turns[0]!, "app:codex");
    expect(h.session.getSnapshot().error).toMatchObject({ message: "Meli couldn’t retry planning this work." });
    h.setRetry({ goalId: "goal", sourceRunId: "old", runId: "next" });
    h.setTurns([{ ...original, state: "queued", runId: "next", canRetryPlanning: false }]);
    const turn = h.session.getSnapshot().turns[0]!;
    await h.session.retryPlanning(turn, "app:codex");
    expect(h.session.getSnapshot().turns[0]).toMatchObject({ id: "turn", goalId: "goal", runId: "next" });
    await h.session.retryPlanning(turn, "app:codex");
    const calls = h.executed.filter((item) => item.name === "retryWorkPlanning");
    expect(calls).toHaveLength(2);
    expect(calls[0]!.text).toContain('source: "app:codex"');
    expect(h.asks).toHaveLength(0);
  });
  it("opens a saved work row returned by id and sends terminal-only replies and follow-ups to that same conversation", async () => {
    const h = harness();
    await h.session.openWork("v1:work:run:abc");
    expect(h.session.getSnapshot().selectedId).toBe("ask-1");
    const first = await h.open("Investigate this failure");
    first.frame({
      aiChatResult: {
        message: { role: "assistant", content: "Missing test input." },
      },
    });
    await h.idle();
    expect(h.session.getSnapshot().turns).toMatchObject([
      {
        id: first.request.requestId,
        state: "done",
        answer: "Missing test input.",
      },
    ]);
    h.setTurns([
      {
        id: first.request.requestId,
        startedAt: "2026-11-02",
        state: "done",
        prompt: "Investigate this failure",
        answer: "Missing test input.",
        activity: [],
      },
    ]);
    const next = await h.open("Which input?");
    next.frame({ aiChunk: { textDelta: "The fixture." } });
    next.frame({ aiChatResult: { message: { content: "The fixture." } } });
    await h.idle();
    expect(h.asks.map((r) => r.conversationId)).toEqual(["ask-1", "ask-1"]);
    expect(
      h.executed.filter((r) => r.name === "createAskConversation"),
    ).toHaveLength(0);
    expect(h.session.getSnapshot().turns.map((t) => t.answer)).toEqual([
      "Missing test input.",
      "The fixture.",
    ]);
  });
  it("creates a private conversation, keeps a background goal when the terminal reply has no body, then answers its actual approval", async () => {
    const h = harness(),
      turn = await h.open("Prepare the move");
    turn.frame({
      aiChunk: {
        metadata: {
          ask: {
            id: "journal",
            kind: "run",
            phase: "waiting",
            arguments: {
              runId: "r1",
              goalId: "g1",
              workStatus: "waiting",
              background: true,
            },
          },
        },
      },
    });
    turn.frame({ aiChatResult: { message: { content: "" } } });
    await h.idle();
    expect(h.session.getSnapshot().turns[0]).toMatchObject({
      id: turn.request.requestId,
      goalId: "g1",
      runId: "r1",
      state: "waiting",
    });
    expect(
      h.executed.find((x) => x.name === "createAskConversation")?.text,
    ).toContain(turn.request.requestId);
    const q: Question = {
      id: "q1",
      text: "Which machine?",
      kind: "text",
      options: [],
    };
    await h.session.answerQuestion(q, { text: "Staging" });
    const call = h.executed.find((x) => x.name === "decideApproval")!;
    expect(call.text).toContain('approvalId: "q1"');
    expect(call.text).toContain('decision: "answered"');
    expect(call.text).toContain("Staging");
    h.setDecision({ approvalId: "a-different-question", decision: "answered" });
    await expect(
      h.session.answerQuestion(q, { text: "Staging" }),
    ).rejects.toThrow("confirm");
  });
  it("discards a failed stream’s partial answer and offers the run’s server reference", async () => {
    const h = harness(),
      turn = await h.open("Check the work");
    turn.frame({ aiChunk: { textDelta: "Unfinished reply" } });
    turn.frame({
      aiChunk: {
        metadata: {
          ask: {
            id: "terminal",
            kind: "run",
            phase: "failed",
            errorId: "ERR-dcba98",
            name: "sensitive diagnostic",
            arguments: { error: "sensitive diagnostic" },
          },
        },
      },
    });
    await vi.waitFor(() =>
      expect(h.session.getSnapshot().turns[0]?.state).toBe("error"),
    );
    turn.frame({
      queryError: { error: { message: "sensitive diagnostic ERR-abcdef" } },
    });
    await h.idle();
    const snapshot = h.session.getSnapshot().turns[0]!;
    expect(snapshot).toMatchObject({
      state: "error",
      answer: "",
      error: {
        message: "Meli couldn’t finish this work.",
        errorId: "ERR-dcba98",
      },
    });
    expect(JSON.stringify(snapshot)).not.toMatch(
      /sensitive diagnostic|Unfinished reply|ERR-abcdef/,
    );
  });
  it("uses the structured stream reference and keeps it while an older snapshot catches up", async () => {
    const h = harness(),
      turn = await h.open("Check the clock");
    h.setTurns([
      {
        id: turn.request.requestId,
        state: "error",
        error: "operator diagnostics",
      },
    ]);
    turn.frame({
      queryError: {
        error: {
          message: "operator diagnostics with misleading ERR-123abc",
          metadata: { errorId: "ERR-fdec01" },
        },
      },
    });
    await h.idle();
    expect(h.session.getSnapshot().turns[0]?.error).toMatchObject({
      message: "Meli couldn’t finish this work.",
      errorId: "ERR-fdec01",
    });
    expect(JSON.stringify(h.session.getSnapshot())).not.toMatch(
      /operator diagnostics|ERR-123abc/,
    );
  });
  it("opens legacy failed work without replaying diagnostic text; successful answers stay intact", async () => {
    const h = harness();
    h.setTurns([
      {
        id: "failed",
        state: "done",
        workStatus: "failed",
        prompt: "Explain the failure",
        error: "private diagnostic ERR-badcab",
        answer: "private diagnostic",
        acknowledgement: "private diagnostic",
        activity: [
          {
            id: "bad",
            kind: "action",
            phase: "failed",
            name: "private diagnostic",
            errorId: "ERR-badcab injected",
            arguments: { text: "private diagnostic" },
          },
        ],
      },
      {
        id: "current",
        state: "error",
        errorId: "ERR-00cafe",
        error: "private diagnostic",
      },
      {
        id: "next",
        state: "done",
        answer: "Tests passed on the next run.",
        activity: [
          {
            id: "retry",
            kind: "model",
            phase: "failed",
            error: "private diagnostic",
          },
        ],
      },
    ]);
    await h.session.select("ask-1");
    const [old, current, next] = h.session.getSnapshot().turns;
    expect(old).toMatchObject({
      state: "error",
      answer: "",
      error: { errorId: undefined },
    });
    expect(current?.error).toMatchObject({ errorId: "ERR-00cafe" });
    expect(next?.answer).toBe("Tests passed on the next run.");
    expect(next?.error).toBeUndefined();
    expect(JSON.stringify(h.session.getSnapshot())).not.toMatch(
      /private diagnostic|ERR-badcab/,
    );
  });
  it("reports unexplained empty replies and prevents a failed work selection from starting unrelated work", async () => {
    const h = harness(),
      turn = await h.open("Explain");
    turn.frame({ aiChatResult: { message: { content: "" } } });
    await h.idle();
    expect(h.session.getSnapshot().turns[0]).toMatchObject({
      state: "error",
      error: { message: "Meli finished without an answer. Try asking again." },
    });
    h.setReceipt({});
    await h.session.openWork("unavailable");
    expect(h.session.getSnapshot().selectionError).toBeTruthy();
    expect(h.session.send("Continue", null)).toBe(false);
    h.session.newConversation();
    expect(h.session.getSnapshot().selectionError).toBe("");
  });
});
