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
    messages: { content: string }[];
  }[] = [];
  const executed: { name: string; text: string }[] = [];
  let turns: Data[] = [],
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
  async function open(prompt: string) {
    expect(session.send(prompt, "Fleet")).toBe(true);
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
  it("reports unexplained empty replies and prevents a failed work selection from starting unrelated work", async () => {
    const h = harness(),
      turn = await h.open("Explain");
    turn.frame({ aiChatResult: { message: { content: "" } } });
    await h.idle();
    expect(h.session.getSnapshot().turns[0]).toMatchObject({
      state: "error",
      error: "MemQL finished without an answer.",
    });
    h.setReceipt({});
    await h.session.openWork("unavailable");
    expect(h.session.getSnapshot().selectionError).toBeTruthy();
    expect(h.session.send("Continue", null)).toBe(false);
    h.session.newConversation();
    expect(h.session.getSnapshot().selectionError).toBe("");
  });
});
