import { aiChatStream } from "@znasllc-io/memql-sdk-core/ai";
import { isTransportInterruption } from "@znasllc-io/memql-sdk-core/transport";
import { record, type Data } from "../scene";
import { MeliClient, str, sameRow } from "./client";
import {
  MeliFailure,
  InputHint,
  problem,
  supportId,
  workFailure,
  type MeliMessage,
} from "../problems";
export interface AskActivity {
  errorId?: string;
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
  approvalId?: string;
  goalId?: string;
  runId?: string;
  error?: MeliMessage;
  question?: Question;
  workStatus?: string;
  canRetryPlanning?: boolean;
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
  historyError: MeliMessage;
  error: MeliMessage;
  selectionError: MeliMessage;
  snapshotError: MeliMessage;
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
const interruptedMessage =
  "The connection was interrupted. Checking your saved work.";
const loadingProblem = (e: unknown) =>
  problem(e, "Meli couldn’t open this work.");
function isFailed(value: unknown) {
  return value === "error" || value === "failed";
}
function readActivity(value: unknown): AskActivity | undefined {
  if (
    !record(value) ||
    typeof value.id !== "string" ||
    typeof value.kind !== "string" ||
    typeof value.phase !== "string"
  )
    return;
  const { id, kind, phase } = value;
  if (kind === "run" && phase === "waiting" && record(value.arguments)) {
    const { runId, goalId, workTitle, workStatus, background } =
      value.arguments;
    return {
      id,
      kind,
      phase,
      arguments: { runId, goalId, workTitle, workStatus, background },
    };
  }
  if (
    isFailed(phase) ||
    phase === "cancelled" ||
    value.error ||
    supportId(value)
  ) {
    // Older journals kept diagnostics in names, text and tool arguments. A
    // failed observation has no action to replay from a conversation.
    return { id, kind, phase, errorId: supportId(value) };
  }
  return {
    id,
    kind,
    phase,
    name: str(value, "name"),
    app: str(value, "app"),
    navigate: value.navigate === true,
    arguments: record(value.arguments) ? value.arguments : undefined,
  };
}
function readTurn(raw: unknown): Turn | null {
  if (!record(raw) || typeof raw.id !== "string") return null;
  const activity = (Array.isArray(raw.activity) ? raw.activity : []).flatMap(
    (value) => readActivity(value) ?? [],
  );
  const interrupted = raw.state === "interrupted";
  const failed =
    isFailed(raw.state) ||
    isFailed(raw.workStatus) ||
    raw.workStatus === "cancelled" ||
    raw.state === "cancelled" ||
    !!raw.error;
  const terminal = activity
    .slice()
    .reverse()
    .find(
      (a) => a.kind === "run" && (isFailed(a.phase) || a.phase === "cancelled"),
    );
  const failure = failed
    ? new MeliFailure(
        raw.workStatus === "cancelled" || raw.state === "cancelled"
          ? "This work was cancelled."
          : workFailure,
        supportId(raw) ? raw : terminal,
      )
    : undefined;
  return {
    approvalId: str(raw, "approvalId") || undefined,
    goalId: str(raw, "goalId") || undefined,
    runId: str(raw, "runId") || undefined,
    workTitle: str(raw, "workTitle") || undefined,
    workStatus: str(raw, "workStatus") || undefined,
    canRetryPlanning: raw.canRetryPlanning === true,
    error: interrupted ? interruptedMessage : failure,
    acknowledgement:
      failed || interrupted ? undefined : str(raw, "acknowledgement"),
    question: failed ? undefined : raw.question,
    id: raw.id,
    startedAt: str(raw, "startedAt"),
    prompt: str(raw, "prompt"),
    state: failed && !interrupted ? "error" : str(raw, "state"),
    answer: failed || interrupted ? "" : str(raw, "answer"),
    activity,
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
      if (!c.signal.aborted)
        this.patch({
          historyError: problem(e, "Meli couldn’t load your work history."),
        });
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
        const local = this.v.turns.find((t) => t.id === turn.id);
        if (
          turn.error instanceof MeliFailure &&
          !turn.error.errorId &&
          local?.error instanceof MeliFailure &&
          local.error.errorId
        )
          turn = { ...turn, error: local.error };
        if (!this.unconfirmed.has(turn.id)) return turn;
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
            ? { selectionError: loadingProblem(e) }
            : { snapshotError: loadingProblem(e) },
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
          selectionError: loadingProblem(e),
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
    provider?: string,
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
    void this.run(prompt, context, requestId, c, onReceipt, provider);
    return true;
  }
  private async run(
    prompt: string,
    context: string | null,
    id: string,
    c: AbortController,
    onReceipt?: () => void,
    provider?: string,
  ) {
    let conversationId = this.v.selectedId;
    let terminalFailure: MeliFailure | undefined;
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
          ...(provider ? { provider } : {}),
        },
      );
      let text = "",
        backgroundState = "";
      const [terminal] = await Promise.all([
        stream.result,
        (async () => {
          for await (const delta of stream.deltas) {
            if (c.signal.aborted) return;
            if (delta.textDelta && !terminalFailure) {
              text += delta.textDelta;
              this.updateTurn(id, (t) => ({ ...t, answer: text }));
            }
            const a = readActivity(delta.metadata?.ask);
            if (!a) continue;
            if (
              a.kind === "run" &&
              (isFailed(a.phase) || a.phase === "cancelled")
            ) {
              terminalFailure = new MeliFailure(
                a.phase === "cancelled"
                  ? "This work was cancelled."
                  : workFailure,
                a,
              );
              this.updateTurn(id, (t) => ({
                ...t,
                answer: "",
                acknowledgement: undefined,
                state: "error",
                error: terminalFailure,
              }));
            }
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
      if (terminalFailure) throw terminalFailure;
      const answer = text.trim() ? text : (terminal.message?.content ?? "");
      if (!answer.trim() && !backgroundState)
        throw new MeliFailure(
          "Meli finished without an answer. Try asking again.",
        );
      this.updateTurn(id, (t) => ({
        ...t,
        answer,
        state: backgroundState || "done",
        ...(backgroundState && answer ? { acknowledgement: answer } : {}),
      }));
    } catch (e) {
      if (!c.signal.aborted) {
        const interrupted = !terminalFailure && isTransportInterruption(e);
        const text = interrupted
          ? interruptedMessage
          : supportId(e)
            ? problem(e, workFailure)
            : (terminalFailure ?? problem(e, workFailure));
        this.updateTurn(id, (t) => ({
          ...t,
          state: interrupted ? "interrupted" : "error",
          error: text,
          answer: "",
          acknowledgement: undefined,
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
  retryPlanning = async (turn: Turn, source: string) => {
    const conversationId = this.v.selectedId;
    if (!this.live || this.v.busy || this.v.loading || !conversationId ||
        !turn.canRetryPlanning || !turn.runId || !turn.goalId ||
        !this.v.turns.some((t) => t.id === turn.id && t.runId === turn.runId && t.canRetryPlanning)) return;
    const revision = this.generation;
    const c = new AbortController();
    this.active = c;
    this.patch({ busy: true, error: "" });
    try {
      const { rows } = await this.client.read("retryPlanning", { runId: turn.runId, source }, { signal: c.signal });
      const row = rows[0];
      if (!row || !sameRow(str(row, "goalId"), turn.goalId) ||
          !sameRow(str(row, "sourceRunId"), turn.runId) || !str(row, "runId") ||
          sameRow(str(row, "runId"), turn.runId))
        throw Error("Invalid planning receipt");
      if (!c.signal.aborted && revision === this.generation)
        await this.refresh(conversationId);
    } catch (e) {
      if (!c.signal.aborted && revision === this.generation)
        this.patch({ error: problem(e, "Meli couldn’t retry planning this work.") });
    } finally {
      if (this.active === c && revision === this.generation) {
        this.active = undefined;
        this.patch({ busy: false });
      }
    }
  };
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
      throw new InputHint(
        "Meli couldn’t confirm your answer. Check your work before trying again.",
      );
    if (row.resumeError)
      throw new MeliFailure(
        "Your answer was saved. Meli couldn’t resume this work.",
        row,
      );
    if (this.v.selectedId) await this.refresh(this.v.selectedId);
  };
}
