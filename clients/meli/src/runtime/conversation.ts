import { aiChatStream } from "@znasllc-io/memql-sdk-core/ai";
import { isTransportInterruption } from "@znasllc-io/memql-sdk-core/transport";
import { record, type Data } from "../scene";
import { MeliClient, str, sameRow } from "./client";
export interface AskActivity {
  id: string;
  kind: string;
  phase: string;
  name?: string;
  app?: string;
  navigate?: boolean;
  arguments?: Data;
  at?: string;
}
export interface Question {
  presentation?: "layouts";
  id: string;
  text: string;
  kind: "text" | "choice" | "multi";
  options: { value: string; label: string; wireframe?: string }[];
  optional?: boolean;
  continued?: boolean;
  choiceOnly?: boolean;
  resumeAnswer?: Data;
}
export interface Turn {
  id: string;
  startedAt: string;
  prompt: string;
  answer: string;
  state: string;
  activity: AskActivity[];
  goalId?: string;
  runId?: string;
  error?: string;
  question?: Question;
  workStatus?: string;
  workTitle?: string;
  acknowledgement?: string;
}
interface Conversation {
  id: string;
  title: string;
  createdAt?: string;
}
interface State {
  selectedId: string | null;
  turns: Turn[];
  conversations: Conversation[];
  busy: boolean;
  loading: boolean;
  openingId: string;
  historyHasMore: boolean;
  historyLoading: boolean;
  historyError: string;
  error: string;
  selectionError: string;
  snapshotError: string;
}
const initial = (): State => ({
  selectedId: null,
  turns: [],
  conversations: [],
  busy: false,
  loading: false,
  openingId: "",
  historyHasMore: false,
  historyLoading: false,
  historyError: "",
  error: "",
  selectionError: "",
  snapshotError: "",
});
const problem = (e: unknown) => (e instanceof Error ? e.message : String(e));
function readTurn(raw: unknown): Turn | null {
  if (!record(raw) || typeof raw.id !== "string") return null;
  return {
    ...raw,
    id: raw.id,
    startedAt: str(raw, "startedAt"),
    prompt: str(raw, "prompt"),
    state: str(raw, "state"),
    answer: str(raw, "answer"),
    activity: (Array.isArray(raw.activity) ? raw.activity : []).filter(
      (a): a is AskActivity =>
        record(a) &&
        typeof a.id === "string" &&
        typeof a.kind === "string" &&
        typeof a.phase === "string",
    ),
  } as Turn;
}
export class ConversationSession {
  // A saved transcript can lag the delivered stream. Keep only turns whose
  // durable version has not caught up in this selected conversation.
  private unconfirmed = new Set<string>();
  private v = initial();
  private listeners = new Set<() => void>();
  private timer?: ReturnType<typeof setInterval>;
  private readingHistory = false;
  private cursor = "";
  private active?: AbortController;
  private observation?: AbortController;
  private history?: AbortController;
  private generation = 0;
  private live = true;
  constructor(private client: MeliClient) {}
  getSnapshot = () => this.v;
  subscribe = (listener: () => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };
  private patch(fields: Partial<State>) {
    if (!this.live) return;
    this.v = { ...this.v, ...fields };
    this.listeners.forEach((fn) => fn());
  }
  activate() {
    this.live = true;
  }
  dispose() {
    this.live = false;
    this.generation++;
    this.active?.abort();
    this.observation?.abort();
    this.history?.abort();
    clearInterval(this.timer);
  }
  retainHistory() {
    void this.historyPage(false);
    this.timer = setInterval(() => {
      if (document.hidden) return;
      if (this.v.selectedId && !this.v.busy && !this.v.loading)
        void this.refresh(this.v.selectedId);
    }, 4000);
    return () => clearInterval(this.timer);
  }
  loadMoreHistory = () =>
    this.cursor ? this.historyPage(true) : Promise.resolve();
  private async historyPage(more: boolean) {
    if (this.readingHistory) return;
    this.readingHistory = true;
    const c = new AbortController();
    this.history = c;
    this.patch({ historyLoading: true });
    try {
      const p = await this.client.read(
        "history",
        {},
        { signal: c.signal, cursor: more ? this.cursor : undefined },
      );
      if (c.signal.aborted) return;
      const list = p.rows
        .filter((r) => typeof r.id === "string")
        .map((r) => ({
          id: str(r, "id"),
          title: str(r, "title"),
          createdAt: str(r, "createdAt"),
        }));
      this.cursor = p.cursor;
      this.patch({
        conversations: [
          ...new Map(
            [...(more ? this.v.conversations : []), ...list].map((r) => [
              r.id,
              r,
            ]),
          ).values(),
        ],
        historyHasMore: !!this.cursor,
        historyError: "",
      });
    } catch (e) {
      if (!c.signal.aborted) this.patch({ historyError: problem(e) });
    } finally {
      this.readingHistory = false;
      this.patch({ historyLoading: false });
    }
  }
  newConversation() {
    this.generation++;
    this.unconfirmed.clear();
    this.active?.abort();
    this.observation?.abort();
    this.observation = undefined;
    this.patch({
      selectedId: null,
      turns: [],
      busy: false,
      loading: false,
      openingId: "",
      error: "",
      selectionError: "",
      snapshotError: "",
    });
  }
  private async refresh(id: string, opening = false) {
    if (this.observation && !opening) return;
    this.observation?.abort();
    const c = new AbortController();
    this.observation = c;
    const rev = this.generation;
    try {
      const { rows } = await this.client.read(
        "transcript",
        { conversationId: id },
        { signal: c.signal },
      );
      const snapshot = rows[0]?.transcript;
      if (!record(snapshot) || !Array.isArray(snapshot.turns))
        throw Error("This conversation is unavailable.");
      if (c.signal.aborted || rev !== this.generation) return;
      const saved = snapshot.turns.flatMap((t) => readTurn(t) ?? []);
      const ids = new Set(saved.map((turn) => turn.id));
      const turns = saved.map((turn) => {
        if (!this.unconfirmed.has(turn.id)) return turn;
        const local = this.v.turns.find((t) => t.id === turn.id);
        if (turn.state === "streaming" && local && local.state !== "streaming")
          return local;
        if (
          local?.state === "done" &&
          local.answer &&
          !turn.answer &&
          !turn.error
        )
          return { ...turn, answer: local.answer };
        this.unconfirmed.delete(turn.id);
        return turn;
      });
      turns.push(
        ...this.v.turns.filter(
          (t) => this.unconfirmed.has(t.id) && !ids.has(t.id),
        ),
      );
      this.patch({
        selectedId: id,
        turns,
        snapshotError: "",
        selectionError: "",
        ...(!this.unconfirmed.size ? { error: "" } : {}),
      });
    } catch (e) {
      if (!c.signal.aborted && rev === this.generation)
        this.patch(
          opening
            ? { selectionError: problem(e) }
            : { snapshotError: problem(e) },
        );
    } finally {
      if (this.observation === c) {
        this.observation = undefined;
        this.patch({ openingId: "", loading: false });
      }
    }
  }
  select = async (id: string) => {
    this.newConversation();
    this.patch({ openingId: id, loading: true });
    await this.refresh(id, true);
  };
  openWork = async (runId: string) => {
    this.newConversation();
    const rev = this.generation;
    this.patch({ openingId: runId, loading: true });
    try {
      const { rows } = await this.client.read("openWork", { runId });
      const id = rows[0] && str(rows[0], "id");
      if (rev !== this.generation) return;
      if (!id) throw Error("This work has no conversation.");
      await this.select(id);
    } catch (e) {
      if (rev === this.generation)
        this.patch({
          loading: false,
          openingId: "",
          selectionError: problem(e),
        });
    }
  };
  private updateTurn(id: string, f: (t: Turn) => Turn) {
    this.patch({ turns: this.v.turns.map((t) => (t.id === id ? f(t) : t)) });
  }
  send(
    prompt: string,
    context: string | null,
    requestId: string = crypto.randomUUID(),
    onReceipt?: () => void,
  ) {
    if (
      !prompt.trim() ||
      this.v.busy ||
      this.v.loading ||
      this.v.selectionError ||
      !this.live
    )
      return false;
    this.unconfirmed.add(requestId);
    this.observation?.abort();
    this.observation = undefined;
    this.active?.abort();
    const c = new AbortController();
    this.active = c;
    this.patch({
      busy: true,
      error: "",
      turns: [
        ...this.v.turns,
        {
          id: requestId,
          startedAt: new Date().toISOString(),
          prompt,
          answer: "",
          state: "streaming",
          activity: [],
        },
      ],
    });
    void this.run(prompt, context, requestId, c, onReceipt);
    return true;
  }
  private async run(
    prompt: string,
    context: string | null,
    id: string,
    c: AbortController,
    onReceipt?: () => void,
  ) {
    let conversationId = this.v.selectedId;
    try {
      if (!conversationId) {
        const { rows } = await this.client.read(
          "create",
          { requestId: id, title: "New conversation" },
          { signal: c.signal },
        );
        if (c.signal.aborted) return;
        conversationId = rows[0] ? str(rows[0], "id") : null;
        if (!conversationId)
          throw Error("The conversation could not be created.");
        this.patch({ selectedId: conversationId });
      }
      const stream = aiChatStream(
        this.client.connection.dispatcher,
        [{ role: "user", content: prompt }],
        {
          signal: c.signal,
          conversationId,
          requestId: id,
          pageContext: context ?? "",
          executionDestination: "auto",
        },
      );
      let text = "",
        backgroundState = "";
      const [terminal] = await Promise.all([
        stream.result,
        (async () => {
          for await (const delta of stream.deltas) {
            if (c.signal.aborted) return;
            if (delta.textDelta) {
              text += delta.textDelta;
              this.updateTurn(id, (t) => ({ ...t, answer: text }));
            }
            const activity = delta.metadata?.ask;
            if (
              !record(activity) ||
              typeof activity.id !== "string" ||
              typeof activity.kind !== "string" ||
              typeof activity.phase !== "string"
            )
              continue;
            const a = activity as unknown as AskActivity;
            const run = a.kind === "run" ? a.arguments : undefined;
            if (run?.goalId && onReceipt) {
              onReceipt();
              onReceipt = undefined;
            }
            if (
              a.kind === "run" &&
              (run?.background === true ||
                a.phase === "queued" ||
                a.phase === "waiting")
            )
              backgroundState = a.phase === "waiting" ? "waiting" : "queued";
            this.updateTurn(id, (t) => ({
              ...t,
              activity: [...t.activity.filter((o) => o.id !== a.id), a],
              ...(typeof run?.runId === "string" ? { runId: run.runId } : {}),
              ...(typeof run?.goalId === "string"
                ? { goalId: run.goalId }
                : {}),
              ...(typeof run?.workTitle === "string"
                ? { workTitle: run.workTitle }
                : {}),
              ...(typeof run?.workStatus === "string"
                ? { workStatus: run.workStatus }
                : {}),
              ...(backgroundState ? { state: backgroundState } : {}),
            }));
          }
        })(),
      ]);
      if (c.signal.aborted) return;
      const answer = text.trim() ? text : (terminal.message?.content ?? "");
      if (!answer.trim() && !backgroundState)
        throw Error("MemQL finished without an answer.");
      this.updateTurn(id, (t) => ({
        ...t,
        answer,
        state: backgroundState || "done",
        ...(backgroundState && answer ? { acknowledgement: answer } : {}),
      }));
    } catch (e) {
      if (!c.signal.aborted) {
        const interrupted = isTransportInterruption(e);
        const text = interrupted
          ? "Connection interrupted. Checking the saved turn."
          : problem(e);
        this.patch({ error: text });
        this.updateTurn(id, (t) => ({
          ...t,
          state: interrupted ? "interrupted" : "error",
          error: text,
        }));
      }
    } finally {
      if (!c.signal.aborted && this.active === c) {
        this.active = undefined;
        this.patch({ busy: false });
        if (conversationId) {
          await this.refresh(conversationId);
          if (
            !this.unconfirmed.has(id) &&
            this.v.selectedId === conversationId &&
            this.v.turns.some(
              (t) =>
                t.id === id &&
                !["error", "interrupted", "streaming"].includes(t.state),
            )
          )
            onReceipt?.();
        }
        void this.historyPage(false);
      }
    }
  }
  answerQuestion = async (q: Question, answer: Data) => {
    const { rows } = await this.client.read("decide", {
      approvalId: q.id,
      decision: "answered",
      answer,
    });
    const row = rows[0];
    if (
      !row ||
      !sameRow(str(row, "approvalId"), q.id) ||
      row.decision !== "answered"
    )
      throw Error("The cluster did not confirm the answer.");
    if (row.resumeError) throw Error(str(row, "resumeError"));
    if (this.v.selectedId) await this.refresh(this.v.selectedId);
  };
}
