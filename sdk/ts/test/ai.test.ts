// Mock-dispatcher tests for the SI surface (aiChat / aiChatStream /
// aiSuggest). The mock fakes
// Dispatcher's send / sendAndWait / registerStream paths so we can
// drive replies into the SDK without spinning up a real WebSocket.
//
// Run via `npm test` (compiles to dist-test/ first, then `node
// --test`).

import test from "node:test";
import assert from "node:assert/strict";

import { aiChat, aiChatStream } from "../src/ai/chat.js";
import { aiSuggest } from "../src/ai/suggest.js";
import type { Dispatcher } from "../src/client/dispatcher.js";
import type { ClientMessage, ServerMessage } from "../src/client/wire.js";

interface SentMessage {
  msg: ClientMessage;
  messageId: string;
}

class MockDispatcher {
  readonly sent: SentMessage[] = [];
  // sendAndWait pending replies keyed by messageId.
  private pendingReplies = new Map<string, (msg: ServerMessage) => void>();
  // registerStream listeners keyed by requestId.
  private streams = new Map<string, (msg: ServerMessage) => void>();
  private nextId = 0;

  send(msg: ClientMessage): string {
    const id = msg.messageId ?? `mock-${this.nextId++}`;
    this.sent.push({ msg: { ...msg, messageId: id }, messageId: id });
    return id;
  }

  async sendAndWait(msg: ClientMessage, signal?: AbortSignal): Promise<ServerMessage> {
    const id = msg.messageId ?? `mock-${this.nextId++}`;
    this.sent.push({ msg: { ...msg, messageId: id }, messageId: id });
    return new Promise<ServerMessage>((resolve, reject) => {
      if (signal?.aborted) {
        reject(new Error("aborted"));
        return;
      }
      this.pendingReplies.set(id, resolve);
      if (signal) {
        signal.addEventListener(
          "abort",
          () => {
            this.pendingReplies.delete(id);
            reject(new Error("aborted"));
          },
          { once: true },
        );
      }
    });
  }

  registerStream(requestId: string, handler: (msg: ServerMessage) => void): () => void {
    this.streams.set(requestId, handler);
    return () => {
      if (this.streams.get(requestId) === handler) this.streams.delete(requestId);
    };
  }

  // Drive a server-to-client correlateTo reply for the most-recently
  // sent message. Test helper, not part of the real Dispatcher
  // surface.
  reply(payload: Record<string, unknown>): void {
    const last = this.sent.at(-1);
    if (!last) throw new Error("MockDispatcher.reply: nothing sent yet");
    const resolver = this.pendingReplies.get(last.messageId);
    if (!resolver) throw new Error(`MockDispatcher.reply: no pending entry for ${last.messageId}`);
    this.pendingReplies.delete(last.messageId);
    resolver({ correlateTo: last.messageId, ...payload } as ServerMessage);
  }

  // Drive a streaming frame keyed by requestId.
  streamFrame(requestId: string, payload: Record<string, unknown>): void {
    const handler = this.streams.get(requestId);
    if (!handler) throw new Error(`MockDispatcher.streamFrame: no listener for ${requestId}`);
    handler({ correlateTo: this.sent.at(-1)?.messageId, ...payload } as ServerMessage);
  }

  // Most-recently sent envelope (after id stamping).
  lastSent(): ClientMessage {
    const last = this.sent.at(-1);
    if (!last) throw new Error("MockDispatcher.lastSent: nothing sent yet");
    return last.msg;
  }

  // Most-recent requestId visible on the sent payload, regardless of
  // which oneof slot it lives under.
  lastRequestId(): string {
    const msg = this.lastSent() as unknown as Record<string, unknown>;
    for (const v of Object.values(msg)) {
      if (v && typeof v === "object" && "requestId" in v) {
        const rid = (v as { requestId?: string }).requestId;
        if (typeof rid === "string" && rid) return rid;
      }
    }
    throw new Error("MockDispatcher.lastRequestId: no requestId found");
  }

  asDispatcher(): Dispatcher {
    // The SI surface uses send / sendAndWait / registerStream only.
    return this as unknown as Dispatcher;
  }
}

test("aiChat -- one-shot round trip resolves with assistant message", async () => {
  const mock = new MockDispatcher();
  const promise = aiChat(
    mock.asDispatcher(),
    [{ role: "user", content: "Hi there" }],
    { provider: "chat54Mini" },
  );

  const sent = mock.lastSent() as unknown as { aiChat?: { messages?: unknown[]; provider?: string; stream?: boolean; requestId?: string } };
  assert.ok(sent.aiChat, "aiChat payload present");
  assert.equal(sent.aiChat?.provider, "chat54Mini");
  assert.equal(sent.aiChat?.stream, undefined, "stream flag omitted on one-shot");
  assert.equal(sent.aiChat?.messages?.length, 1);

  mock.reply({
    aiChatResult: {
      requestId: mock.lastRequestId(),
      message: { role: "assistant", content: "Hello!" },
    },
  });

  const result = await promise;
  assert.equal(result.message.role, "assistant");
  assert.equal(result.message.content, "Hello!");
  assert.equal(result.provider, "chat54Mini");
});

test("aiChat -- throws on QueryError reply", async () => {
  const mock = new MockDispatcher();
  const promise = aiChat(mock.asDispatcher(), [{ role: "user", content: "Hi" }]);
  mock.reply({ queryError: { requestId: mock.lastRequestId(), error: { message: "boom" } } });
  await assert.rejects(promise, /aiChat: boom/);
});

test("chat modes carry an optional selected-machine pin verbatim", async () => {
  for (const stream of [false, true]) {
    for (const fleetRegistrationId of [undefined, "new-pop-os-machine"]) {
      const mock = new MockDispatcher();
      const opts = { provider: "fleet:qwen3.8:27b", fleetRegistrationId };
      const messages = [{ role: "user", content: "hello" }];
      const promise = stream
        ? aiChatStream(mock.asDispatcher(), messages, opts).result
        : aiChat(mock.asDispatcher(), messages, opts);
      const sent = mock.lastSent() as unknown as { aiChat: Record<string, unknown> };
      assert.equal(sent.aiChat.fleetRegistrationId, fleetRegistrationId);
      assert.equal(Object.hasOwn(sent.aiChat, "fleetRegistrationId"), fleetRegistrationId !== undefined);
      const reply = { aiChatResult: { requestId: mock.lastRequestId(), message: { role: "assistant", content: "hello" } } };
      if (stream) mock.streamFrame(mock.lastRequestId(), reply);
      else mock.reply(reply);
      await promise;
    }
  }
});

// A conversation's route is two fields on the wire: `provider` names the
// source ("app:claude-code", "fleet:strongest", ...) and `level` how much
// intelligence the call needs ("fast" | "strong" | "reasoning"). Empty means
// Auto -- the cluster's rules decide -- so an empty value is OMITTED rather
// than sent as "", exactly like `provider`.
test("chat modes carry an optional level beside the provider, omitted when empty", async () => {
  for (const stream of [false, true]) {
    for (const level of [undefined, "", "fast", "reasoning"]) {
      const mock = new MockDispatcher();
      const opts = { provider: "app:claude-code", level };
      const messages = [{ role: "user", content: "hello" }];
      const promise = stream
        ? aiChatStream(mock.asDispatcher(), messages, opts).result
        : aiChat(mock.asDispatcher(), messages, opts);
      const sent = mock.lastSent() as unknown as { aiChat: Record<string, unknown> };
      assert.equal(sent.aiChat.provider, "app:claude-code");
      assert.equal(Object.hasOwn(sent.aiChat, "level"), Boolean(level), `level ${JSON.stringify(level)} stream=${stream}`);
      if (level) assert.equal(sent.aiChat.level, level);
      const reply = { aiChatResult: { requestId: mock.lastRequestId(), message: { role: "assistant", content: "hello" } } };
      if (stream) mock.streamFrame(mock.lastRequestId(), reply);
      else mock.reply(reply);
      await promise;
    }
  }
});

// Ask attachments are bare Library artifact ids, sent only when there are any.
test("chat modes carry attached artifact ids, omitted when there are none", async () => {
  for (const stream of [false, true]) {
    for (const attachmentArtifactIds of [undefined, [], ["artifact-a", "artifact-b"]]) {
      const mock = new MockDispatcher();
      const opts = { conversationId: "c1", attachmentArtifactIds };
      const messages = [{ role: "user", content: "read these" }];
      const promise = stream
        ? aiChatStream(mock.asDispatcher(), messages, opts).result
        : aiChat(mock.asDispatcher(), messages, opts);
      const sent = mock.lastSent() as unknown as { aiChat: Record<string, unknown> };
      assert.equal(Object.hasOwn(sent.aiChat, "attachmentArtifactIds"), Boolean(attachmentArtifactIds?.length));
      if (attachmentArtifactIds?.length) assert.deepEqual(sent.aiChat.attachmentArtifactIds, attachmentArtifactIds);
      const reply = { aiChatResult: { requestId: mock.lastRequestId(), message: { role: "assistant", content: "ok" } } };
      if (stream) mock.streamFrame(mock.lastRequestId(), reply);
      else mock.reply(reply);
      await promise;
    }
  }
});

test("aiChat -- rejects empty messages array", async () => {
  const mock = new MockDispatcher();
  await assert.rejects(
    () => aiChat(mock.asDispatcher(), []),
    /messages array must be non-empty/,
  );
});

test("aiChat -- propagates AbortSignal", async () => {
  const mock = new MockDispatcher();
  const ac = new AbortController();
  const promise = aiChat(
    mock.asDispatcher(),
    [{ role: "user", content: "Hi" }],
    { signal: ac.signal },
  );
  ac.abort();
  await assert.rejects(promise);
});

test("aiChatStream -- chunks land in deltas iterator, final result resolves", async () => {
  const mock = new MockDispatcher();
  const handle = aiChatStream(mock.asDispatcher(), [{ role: "user", content: "Hello" }]);

  const sent = mock.lastSent() as unknown as { aiChat?: { stream?: boolean; requestId?: string } };
  assert.equal(sent.aiChat?.stream, true);
  const requestId = mock.lastRequestId();

  // Drive 3 chunks then the terminal result.
  const collected: string[] = [];
  const consume = (async () => {
    for await (const d of handle.deltas) {
      if (d.textDelta) collected.push(d.textDelta);
    }
  })();

  mock.streamFrame(requestId, { aiChunk: { requestId, index: 0, textDelta: "Hel" } });
  mock.streamFrame(requestId, { aiChunk: { requestId, index: 1, textDelta: "lo " } });
  mock.streamFrame(requestId, { aiChunk: { requestId, index: 2, textDelta: "world" } });
  mock.streamFrame(requestId, {
    aiChatResult: {
      requestId,
      message: { role: "assistant", content: "Hello world" },
    },
  });

  const result = await handle.result;
  await consume;

  assert.deepEqual(collected, ["Hel", "lo ", "world"]);
  assert.equal(result.message.content, "Hello world");
});

test("aiChatStream -- queryError surfaces on result + iterator", async () => {
  const mock = new MockDispatcher();
  const handle = aiChatStream(mock.asDispatcher(), [{ role: "user", content: "x" }]);
  const requestId = mock.lastRequestId();

  mock.streamFrame(requestId, {
    queryError: { requestId, error: { message: "Work could not continue.", metadata: { errorId: "ERR-a1b2c3" } } },
  });

  const expected = { message: "aiChatStream: Work could not continue.", errorId: "ERR-a1b2c3" };
  await assert.rejects(handle.result, expected);
  await assert.rejects(Promise.resolve(handle.deltas[Symbol.asyncIterator]().next()), expected);
});

test("aiSuggest -- forwards domain + payload, returns structured result", async () => {
  const mock = new MockDispatcher();
  const promise = aiSuggest(
    mock.asDispatcher(),
    "spaceTitle",
    { description: "a brainstorm session" },
  );

  const sent = mock.lastSent() as unknown as { aiSuggest?: { domain?: string; payload?: Record<string, unknown> } };
  assert.equal(sent.aiSuggest?.domain, "spaceTitle");
  assert.deepEqual(sent.aiSuggest?.payload, { description: "a brainstorm session" });

  mock.reply({
    aiSuggestResult: {
      requestId: mock.lastRequestId(),
      domain: "spaceTitle",
      result: { title: "Brainstorm session" },
    },
  });

  const result = await promise;
  assert.equal(result.domain, "spaceTitle");
  assert.deepEqual(result.result, { title: "Brainstorm session" });
});

test("aiSuggest -- rejects empty domain", async () => {
  const mock = new MockDispatcher();
  await assert.rejects(
    () => aiSuggest(mock.asDispatcher(), "", {}),
    /domain string must be non-empty/,
  );
});
