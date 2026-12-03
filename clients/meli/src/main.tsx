import type { HistoryCache } from "./runtime/history";
import { History } from "./runtime/history";
import { createRoot } from "react-dom/client";
import {
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import { RuntimeProvider, useRuntime, useFeed } from "./runtime/Runtime";
import {
  runFromRow,
  approvalFromRow,
  approvalIsPending,
  sameRow,
  pipelineFromRow,
} from "./runtime/client";
import { GoalPlanReview, isGoalExecutionApproval } from "./runtime/Review";
import { AskQuestion } from "./runtime/Question";
import { ConversationSession, type AskActivity } from "./runtime/conversation";
import { useVoice } from "./runtime/voice";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import { api } from "./data";
import { Collection, type ReadInput } from "./CollectionSession";
import {
  declaration,
  discoverBrowse,
  initialBrowse,
  localSpec,
  readCommand,
} from "./collection";
import {
  Receipt,
  sectionGroups,
  flattenGroups,
  type ReceiptGroup,
} from "./receipt";
import { contentOf, fieldsOf, rowLabel } from "./scene";
import { Operation } from "./Operation";
import { Result } from "./Result";
import { record, title, toolsOf, type Data, type Tool } from "./scene";
import {
  today,
  useJourney,
  statusOf,
  type Place,
  type Work,
} from "./navigation";
import { productName } from "./identity";
import { useStageInvestigations } from "./investigations";

import "./style.css";

document.title = productName + " · MemQL";
const message = (e: unknown) => (e instanceof Error ? e.message : String(e));
function Boot() {
  const { access, scope } = useRuntime();
  return (
    <Workspace
      key={JSON.stringify([
        access.userId,
        access.role,
        access.accountIds,
        scope.accessKey,
      ])}
    />
  );
}
function Workspace() {
  const { identity: authSource, scope, access, client } = useRuntime();
  const accessEpoch = scope.accessKey,
    connection = client.connection,
    request = useMemo(() => api(authSource), [authSource]);
  const [session] = useState(() => new ConversationSession(client));
  const state = useSyncExternalStore(session.subscribe, session.getSnapshot),
    historyAllowed = scope.readable.includes("app:ask"),
    workAllowed = historyAllowed || scope.readable.includes("app:nexus");
  const runs = useFeed("runs", workAllowed),
    approvals = useFeed("approvals", workAllowed),
    pipelines = useFeed("pipelines", scope.readable.includes("app:pipelines"));
  const appManifests = scope.apps,
    signOut = () => authSource.logout();
  const historyCache = useMemo<HistoryCache>(() => new Map(), [accessEpoch]);
  const [manual, setManual] = useState<Tool[]>([]),
    [manualError, setManualError] = useState(""),
    [note, setNote] = useState(""),
    [reading, setReading] = useState(false);
  const [start] = useState<Place>(() => ({ type: "time", path: [] })),
    journey = useJourney(start),
    { place } = journey;
  const alive = useRef(true),
    op = useRef<AbortController | null>(null),
    current = useRef(place);
  current.current = place;
  const activeSubmission = useRef("");
  const stores = useMemo(
    () => new Map<string, Receipt>(),
    [accessEpoch, request],
  );
  const receiptAliases = useRef(new Map<string, string>());
  const reader = useRef<ReadInput | null>(null);
  const receiptId =
    place.receiptId ??
    (place.type === "session"
      ? (receiptAliases.current.get(place.id ?? "") ??
        place.id ??
        "session/" + journey.index)
      : "browse/" + journey.index);

  function getReceipt(id = receiptId) {
    let r = stores.get(id);
    if (!r) {
      r = new Receipt();
      stores.set(id, r);
    }
    return r;
  }
  if (
    place.type === "session" &&
    state.selectedId &&
    !state.loading &&
    (!place.id || place.id === state.selectedId)
  ) {
    receiptAliases.current.set(state.selectedId, receiptId);
    getReceipt().conversationId = state.selectedId;
  }
  const allowedReads = new Set(
    manual.filter((t) => t.kind === "query").map((t) => t.app + "/" + t.name),
  );
  for (const r of stores.values()) r.prune(allowedReads);

  const newSessionIds = useRef(new WeakMap<object, string>()),
    handled = useRef(new Set<string>());
  useEffect(() => {
    alive.current = true;
    session.activate();
    return () => {
      alive.current = false;
      op.current?.abort();
      session.dispose();
    };
  }, [session]);
  useEffect(() => {
    if (!connection || !historyAllowed) return;
    return session.retainHistory();
  }, [session, connection, historyAllowed]);
  useEffect(() => {
    let active = true;
    let inflight: AbortController | null = null;
    const load = () => {
      inflight?.abort();
      const abort = new AbortController();
      inflight = abort;
      request("/utcp", "GET", undefined, abort.signal)
        .then((v) => {
          if (active && !abort.signal.aborted) {
            setManual(toolsOf(v));
            setManualError("");
          }
        })
        .catch((e) => {
          if (active && !abort.signal.aborted) {
            setManual([]);
            setManualError(message(e));
          }
        });
    };
    load();
    const timer = window.setInterval(load, 60000);
    window.addEventListener("focus", load);
    return () => {
      active = false;
      inflight?.abort();
      clearInterval(timer);
      window.removeEventListener("focus", load);
    };
  }, [request, accessEpoch]);
  useEffect(() => {
    op.current?.abort();
    op.current = null;
    setReading(false);
    setNote("");
    if (place.type === "session") {
      const id = place.id || newSessionIds.current.get(place);
      if (id && id !== session.getSnapshot().selectedId)
        void session.select(id);
      else if (!id && place.run) {
        session.newConversation();
        void session.openWork(place.run);
      }
    }
  }, [place, session]);
  useEffect(() => {
    if (
      place.type === "session" &&
      !place.id &&
      state.selectedId &&
      !state.loading &&
      !state.openingId
    )
      newSessionIds.current.set(place, state.selectedId);
  }, [place, state.selectedId, state.loading, state.openingId]);
  const seenKey =
    "contour.events." + JSON.stringify([access?.userId, access?.accountIds]);
  const [seenAt, markSeen] = useState(() => {
    try {
      return Number(localStorage.getItem(seenKey)) || 0;
    } catch {
      return 0;
    }
  });
  const allApps = new Map(appManifests.map((a) => [a.id, a.name]));
  for (const t of manual)
    if (!allApps.has(t.app)) allApps.set(t.app, title(t.app));
  const appFor = (app?: string) => (app && allApps.has(app) ? app : undefined);
  const activeTurn = state.turns.at(-1),
    agentApp = activeTurn?.activity
      .slice()
      .reverse()
      .map((a) => appFor(a.app))
      .find(Boolean);
  const context =
    place.type === "context" ||
    place.type === "operation" ||
    place.type === "collection" ||
    place.type === "result"
      ? place.app
      : place.type === "session"
        ? agentApp || place.context
        : undefined;
  function push(next: Place) {
    if (
      !next.receiptId &&
      ["context", "apps", "operation", "result"].includes(next.type)
    )
      journey.push({ ...next, receiptId });
    else journey.push(next);
  }
  function fresh(app?: string) {
    session.newConversation();
    push({ type: "session", context: app });
  }
  const ledger = useMemo(
      () => runs.snapshot.rows.map(runFromRow),
      [runs.snapshot.rows],
    ),
    decisions = useMemo(
      () =>
        approvals.snapshot.rows.map(approvalFromRow).filter(approvalIsPending),
      [approvals.snapshot.rows],
    );
  const pipelineRows = useMemo(
    () => pipelines.snapshot.rows.map(pipelineFromRow),
    [pipelines.snapshot.rows],
  );
  const sourceId =
    place.type === "session" && place.subject?.startsWith("pipeline/")
      ? place.subject.slice(9)
      : "";
  const fromList = pipelineRows.find((p) => sameRow(p.id, sourceId));
  const selectedPipeline = useFeed(
    "pipeline",
    !!sourceId && !fromList && scope.readable.includes("app:pipelines"),
    sourceId,
  );
  const subject =
    fromList ||
    (selectedPipeline.snapshot.rows[0]
      ? pipelineFromRow(selectedPipeline.snapshot.rows[0])
      : undefined);
  const investigation = useStageInvestigations(request, subject);
  const work: Work[] = [
    ...pipelineRows.map((p) => ({
      id: "pipeline/" + p.id,
      run: p.workRunId || undefined,
      name: p.title || p.repository,
      date: p.queuedAt || p.startedAt,
      status: statusOf(p.conclusion || p.status),
      state: p.conclusion || p.status,
      context: "Pipelines",
    })),
    ...ledger
      .map((r) => ({
        id: r.id,
        run: r.id,
        name: r.workTitle || r.automationName || "Work run",
        date: r.createdAt || r.startedAt,
        status: statusOf(r.status),
        state: r.status,
        context: "Work",
      }))
      .filter(
        (r) =>
          !pipelineRows.some((p) => p.workRunId && sameRow(p.workRunId, r.id)),
      ),
    ...state.conversations.map((s) => ({
      id: s.id,
      session: s.id,
      name: s.title || "Session",
      date: s.createdAt ?? "",
      status: -1,
      state: "",
      context:
        s.id === state.selectedId && agentApp
          ? (allApps.get(agentApp) ?? "Ask")
          : "Ask",
    })),
  ];
  function openWork(row: Work) {
    if (
      row.run &&
      ledger.find((r) => sameRow(r.id, row.run!))?.automationName ===
        "reportPipelineStageInvestigation"
    ) {
      const origin = current.current;
      request("/meli/investigations", "POST", {
        decision: "source",
        runId: row.run,
      })
        .then((v) => {
          if (!alive.current || current.current !== origin) return;
          if (record(v) && typeof v.sourceRunId === "string") {
            push({
              type: "session",
              run: row.run,
              context: "pipelines",
              subject: "pipeline/" + v.sourceRunId,
            });
          }
        })
        .catch((e) => {
          if (alive.current && current.current === origin) setNote(message(e));
        });
      return;
    }

    const p = pipelineRows.find((p) => "pipeline/" + p.id === row.id);
    if (p) {
      session.newConversation();
      push({
        type: "session",
        run: p.workRunId || undefined,
        context: "pipelines",
        subject: row.id,
      });
      return;
    }
    push({ type: "session", id: row.session, run: row.run });
  }
  function browseTool(tool: Tool, args: Data = {}, started = false) {
    const spec = declaration(tool);
    if (!spec) return false;
    if (
      !manual.some(
        (t) =>
          t.app === tool.app &&
          t.name === tool.name &&
          t.collection === tool.collection,
      )
    )
      return false;
    const browse = initialBrowse(spec, args);
    browse.started = started;
    push({
      type: "collection",
      receiptId,
      app: tool.app,
      tool: tool.name,
      name: spec.name,
      browse,
    });
    return true;
  }
  function findBrowse(words: string) {
    const match = discoverBrowse(words, manual, context);
    if (
      !match ||
      (place.type === "collection" &&
        place.tool === match.tool.name &&
        !place.local)
    )
      return false;
    const spec = declaration(match.tool)!;
    const pipeline = spec.filters.source && /\bpipelines?\b/i.test(words);
    return browseTool(
      match.tool,
      {
        ...(match.sort ? { sort: match.sort } : {}),
        ...(pipeline ? { source: "pipeline" } : {}),
      },
      !!match.sort,
    );
  }
  function input(words: string) {
    if (reader.current?.place === current.current) {
      reader.current.submit(words);
      return;
    }
    if (findBrowse(words)) return;
    const previous =
      place.type === "session" ? getReceipt().lastPlace : undefined;
    if (previous && allowedReads.has(previous.app + "/" + previous.tool)) {
      const tool = manual.find(
        (t) => t.app === previous.app && t.name === previous.tool,
      );
      const spec = previous.local
        ? localSpec(previous.name, previous.local.rows, previous.local.schema)
        : tool && declaration(tool);
      if (spec) {
        const cmd = readCommand(words, spec);
        if (cmd.type !== "error" && cmd.type !== "goal") {
          push({ ...previous, initialWords: words });
          return;
        }
      }
    }
    void ask(words);
  }
  async function ask(words: string) {
    if (!historyAllowed || !connection) {
      setNote("The agent is unavailable for this account.");
      return;
    }
    if (state.busy || state.loading || state.openingId) {
      setNote("Wait for this session to finish opening.");
      return;
    }
    if (subject && investigation.accept(words)) return;
    let prompt = words;
    if (subject)
      prompt +=
        "\n\nSelected pipeline run: " +
        JSON.stringify({
          id: subject.id,
          workRunId: subject.workRunId,
          repository: subject.repository,
          sha: subject.sha,
          stages: subject.stages.map((s) => ({
            name: s.name,
            status: s.status,
          })),
          conclusion: subject.conclusion,
        });
    if (place.type === "result")
      prompt +=
        "\n\nSelected record context: " +
        JSON.stringify({
          app: place.app,
          tool: place.tool,
          path: place.path,
          label: place.label,
          ...(record(place.data) && typeof place.data.id === "string"
            ? { id: place.data.id }
            : {}),
        });
    if (place.type === "collection") {
      const shown = getReceipt().sections.at(-1);
      prompt +=
        "\n\nSelected record context: " +
        JSON.stringify({
          app: place.app,
          collection: place.name,
          tool: place.tool,
          ...(shown?.type === "batch"
            ? {
                filters: shown.browse.filters,
                sort: shown.browse.sort,
                ids: shown.page.rows
                  .map((r) => r.id)
                  .filter((id) => typeof id === "string"),
              }
            : shown?.type === "detail"
              ? { recordId: shown.record.id, label: shown.label }
              : {}),
          ...(activeTurn?.goalId ? { goalId: activeTurn.goalId } : {}),
        });
    }
    if (place.type !== "session") {
      const linked = getReceipt().conversationId;
      if (!linked) session.newConversation();
      else if (linked !== state.selectedId) {
        await session.select(linked);
        if (session.getSnapshot().selectedId !== linked) return;
      }
      push({ type: "session", id: linked, context, receiptId });
    }
    if (!session.send(prompt, context ?? null))
      setNote("The agent could not start this request.");
    else
      activeSubmission.current = session.getSnapshot().turns.at(-1)?.id ?? "";
  }
  const voice = useVoice(client, input),
    transcript = voice.partial;
  async function operate(tool: Tool, args: Data, proposal?: unknown) {
    const permitted = manual.find(
      (t) => t.name === tool.name && t.app === tool.app && t.kind === tool.kind,
    );
    if (!permitted) throw Error("This operation is no longer available.");
    if (browseTool(tool, args, true)) return;
    if (tool.kind !== "query") {
      ask(
        "Plan " +
          tool.name +
          " in " +
          tool.app +
          " with these arguments: " +
          JSON.stringify(args),
      );
      return;
    }
    op.current?.abort();
    const abort = new AbortController();
    op.current = abort;
    setReading(true);
    const origin = current.current;
    try {
      const result = await request(
        "/utcp/tools/" + encodeURIComponent(tool.name),
        "POST",
        args,
        abort.signal,
      );
      if (
        alive.current &&
        origin === current.current &&
        !abort.signal.aborted
      ) {
        const model = contentOf(result, tool.output);
        const name = model.relation?.field ?? title(tool.name);
        if (
          model.many &&
          (model.rows.length > 10 || getReceipt().sections.length > 0)
        ) {
          const spec = localSpec(name, model.rows, tool.output);
          push({
            type: "collection",
            receiptId,
            app: tool.app,
            tool: tool.name,
            name,
            browse: {
              ...initialBrowse(spec),
              started: model.rows.length <= 10,
            },
            local: {
              rows: model.rows,
              schema: tool.output,
              path: "root/" + crypto.randomUUID(),
            },
          });
          return;
        }
        if (getReceipt().sections.length && !model.many && model.rows[0]) {
          appendDetail(
            model.rows[0],
            rowLabel(model.rows[0], model.fields),
            tool.app,
            tool.name,
          );
          return;
        }
        push({
          type: "result",
          app: tool.app,
          tool: tool.name,
          data: proposal ? { scene: proposal, data: result } : result,
          schema: tool.output,
          label: title(tool.name),
          path: "root",
        });
      }
    } catch (e) {
      if (!abort.signal.aborted && alive.current) setNote(message(e));
    } finally {
      if (op.current === abort && alive.current) setReading(false);
    }
  }
  function activity(a: AskActivity) {
    const app = appFor(a.app);
    const name =
      a.name === "run_query" && typeof a.arguments?.name === "string"
        ? a.arguments.name
        : a.name;
    const t = manual.find((t) => t.name === name && (!app || t.app === app));
    if (t?.kind === "query") {
      const args =
        a.name === "run_query" && record(a.arguments?.args)
          ? a.arguments.args
          : (a.arguments ?? {});
      void operate(t, args);
    } else if (app) push({ type: "context", app });
  }
  useEffect(() => {
    if (
      place.type !== "session" ||
      state.loading ||
      state.openingId ||
      !activeTurn ||
      !manual.length
    )
      return;
    const a = activeTurn.activity
      .slice()
      .reverse()
      .find(
        (item) =>
          item.kind === "action" &&
          ((item.navigate === true && appFor(item.app)) ||
            (activeSubmission.current === activeTurn.id &&
              item.phase === "completed" &&
              manual.some((t) => t.kind === "query" && t.name === item.name))),
      );
    if (a && !handled.current.has(a.id)) {
      handled.current.add(a.id);
      activity(a);
    }
  }, [activeTurn, place, manual, state.loading, state.openingId]);
  const notif = () => {
    const at = Date.now();
    markSeen(at);
    try {
      localStorage.setItem(seenKey, String(at));
    } catch {}
    push({ type: "notifications" });
  };
  const newEvents =
    decisions.filter((a) => Date.parse(a.requestedAt || a.createdAt) > seenAt)
      .length +
    ledger.filter((r) => r.finishedAt && Date.parse(r.finishedAt) > seenAt)
      .length +
    pipelineRows.filter(
      (p) => p.finishedAt && Date.parse(p.finishedAt) > seenAt,
    ).length;
  const base: CanvasView = {
    key: place.type + journey.index,
    heading: "",
    activity:
      voice?.state.phase === "listening" || state.busy || reading
        ? 1
        : place.type === "session" && activeTurn?.state === "error"
          ? 2
          : 0,
    trail: context
      ? (allApps.get(context) ?? title(context))
      : "MemQL workspace",
    ask:
      historyAllowed || manual.some((t) => !!t.collection) ? input : undefined,
    locked: !connection || state.busy || state.loading || !!state.openingId,
    viewNotifications: notif,
    badge: newEvents,
    back: journey.canGoBack
      ? { label: "Back to previous view", invoke: journey.back }
      : place.type === "time" && place.path.length
        ? {
            label: "Zoom out",
            invoke: () => {
              if (place.type === "time")
                push({ type: "time", path: place.path.slice(0, -1) });
            },
          }
        : undefined,
    menu: [
      {
        label: "Today’s work",
        invoke: () => push({ type: "time", path: today() }),
      },
      { label: "All work", invoke: () => push({ type: "time", path: [] }) },
      { label: "Available apps", invoke: () => push({ type: "apps" }) },
      ...(historyAllowed
        ? [{ label: "Start session", invoke: () => fresh() }]
        : []),
      { label: "Sign out", invoke: () => void signOut() },
    ],
    voice:
      voice && (historyAllowed || place.type === "collection")
        ? {
            label:
              voice.state.phase === "idle"
                ? "Speak to agent"
                : "Finish speaking",
            invoke: () => {
              void voice.toggle();
            },
          }
        : undefined,
    message: reading
      ? "Reading from cluster…"
      : note ||
        voice?.state.problem?.message ||
        transcript ||
        (voice?.state.phase === "listening"
          ? "Listening · tap the microphone to send"
          : ""),
  };
  function appendDetail(row: Data, label: string, app: string, tool: string) {
    if (!allowedReads.has(app + "/" + tool)) return;
    const receipt = getReceipt();
    receipt.add({
      type: "detail",
      label,
      record: row,
      app,
      tool,
      fields: fieldsOf(row),
    });
    push({
      type: "collection",
      app,
      tool,
      receiptId,
      name: label,
      detailOnly: true,
      browse: {
        started: false,
        cursor: "",
        prior: [],
        sort: "",
        filters: {},
        fields: [],
      },
      local: { rows: [], schema: {}, path: "detail" },
    });
  }
  function related(
    rows: Data[],
    name: string,
    app: string,
    tool: string,
    path: string,
  ) {
    if (allowedReads.has(app + "/" + tool))
      push({
        type: "collection",
        app,
        tool,
        receiptId,
        name,
        browse: initialBrowse(localSpec(name, rows, {})),
        local: { rows, schema: {}, path },
      });
  }
  const turnsForReceipt =
    place.type === "session" ||
    (getReceipt().conversationId === state.selectedId && !!state.selectedId)
      ? state.turns
      : [];
  const exchanges: ReceiptGroup[] = turnsForReceipt.map((t) => {
    const rows: Entry[] = [];
    if (t.prompt)
      rows.push({
        title: t.prompt
          .split("\n\nSelected pipeline run: ")[0]!
          .split("\n\nSelected record context: ")[0]!,
        detail: "You",
        kind: "utterance",
      });
    if (t.answer || t.error || t.acknowledgement)
      rows.push({
        title: t.answer || t.error || t.acknowledgement || "",
        detail: productName,
        kind: "answer",
      });
    if (!t.answer && t.workTitle)
      rows.push({ title: t.workTitle, detail: t.workStatus || t.state });
    for (const a of t.activity.filter(
      (a) =>
        a.kind === "action" &&
        a.name &&
        (appFor(a.app) || manual.some((t) => a.name === t.name)),
    ))
      rows.push({
        title: title(a.name!),
        detail: [a.app, a.phase].filter(Boolean).join(" · "),
        action: () => activity(a),
      });
    return {
      key: "turn-" + t.id,
      at: Date.parse(t.startedAt) || 0,
      label: t.workTitle || "Exchange",
      entries: rows,
    };
  });
  if (place.type === "collection") {
    const tool = manual.find(
      (t) => t.name === place.tool && t.app === place.app && t.kind === "query",
    );
    if (!tool || (!place.local && !declaration(tool)))
      return (
        <Canvas
          view={{
            ...base,
            heading: "Access changed",
            subtitle: "This collection is no longer available.",
          }}
        />
      );
    return (
      <Collection
        key={
          accessEpoch +
          "/" +
          receiptId +
          "/" +
          tool.name +
          "/" +
          (place.local?.path ?? "")
        }
        place={place}
        tool={tool}
        receipt={getReceipt()}
        exchanges={exchanges}
        request={request}
        view={base}
        open={push}
        goal={ask}
        switchCollection={findBrowse}
        register={(h) => {
          reader.current = h;
          if (h) getReceipt().lastPlace = place;
        }}
      />
    );
  }
  if (place.type === "result") {
    if (
      !allApps.has(place.app) ||
      !manual.some((t) => t.app === place.app && t.name === place.tool)
    )
      return (
        <Canvas
          view={{
            ...base,
            heading: "Access changed",
            subtitle: "This operation is no longer available.",
          }}
        />
      );
    return (
      <Result
        key={base.key}
        place={place}
        request={request}
        view={base}
        open={(next) => {
          if (
            next.type === "result" &&
            (getReceipt().lastPlace || getReceipt().conversationId)
          ) {
            const data = contentOf(next.data, next.schema);
            if (data.many) {
              related(data.rows, next.label, next.app, next.tool, next.path);
              return;
            }
            if (data.rows[0]) {
              appendDetail(data.rows[0], next.label, next.app, next.tool);
              return;
            }
          }
          push(next);
        }}
      />
    );
  }
  if (place.type === "operation") {
    const tool = manual.find(
      (t) => t.app === place.app && t.name === place.tool,
    );
    return tool ? (
      <Operation
        key={base.key}
        tool={tool}
        view={base}
        submit={(args) => operate(tool, args)}
      />
    ) : (
      <Canvas
        view={{
          ...base,
          heading: "Operation unavailable",
          message: manualError,
        }}
      />
    );
  }
  if (place.type === "apps")
    return (
      <Canvas
        view={{
          ...base,
          heading: "Available apps",
          subtitle: allApps.size + " contexts",
          entries: [...allApps]
            .sort(([, a], [, b]) => a.localeCompare(b))
            .map(([app, name]) => ({
              title: name,
              action: () => push({ type: "context", app }),
            })),
          message: note || manualError,
        }}
      />
    );
  if (place.type === "context") {
    const tools = manual.filter((t) => t.app === place.app),
      name = allApps.get(place.app);
    return (
      <Canvas
        view={{
          ...base,
          heading: name ?? "Access changed",
          subtitle: name
            ? tools.length + " discoverable operations"
            : "This context is no longer available.",
          ask: name ? base.ask : undefined,
          actions:
            historyAllowed && name
              ? [
                  {
                    label: "Start session here",
                    invoke: () => fresh(place.app),
                  },
                ]
              : [],
          entries: tools.map((t) => ({
            title: title(t.name),
            detail: t.description || title(t.kind),
            action: () => {
              if (!browseTool(t))
                push({ type: "operation", app: t.app, tool: t.name });
            },
          })),
          message: note || manualError,
        }}
      />
    );
  }
  if (place.type === "time")
    return (
      <History
        key={place.path.join("/") + "/" + !!place.byHour}
        request={request}
        cache={historyCache}
        place={place}
        view={base}
        push={push}
        open={(row) => {
          if (
            row.kind === "worker" ||
            row.kind === "platform" ||
            (!row.run && !row.session && row.kind !== "pipeline")
          )
            push({ type: "activity", row });
          else if (row.kind === "pipeline")
            push({
              type: "session",
              context: "pipelines",
              subject: "pipeline/" + row.id,
              run: row.run,
            });
          else openWork(row);
        }}
      />
    );
  if (place.type === "activity")
    return (
      <Canvas
        view={{
          ...base,
          heading: place.row.name,
          trail: place.row.context,
          entries: [
            {
              title:
                place.row.kind === "platform"
                  ? "Scheduled cluster activity"
                  : "Recorded " + title(place.row.kind) + " activity",
              kind: "section",
            },
            {
              title: "Time",
              detail: new Date(place.row.date).toLocaleString(),
            },
            { title: "Status", detail: place.row.state || "Recorded" },
            { title: "Record", detail: place.row.id },
          ],
          ask: undefined,
          voice: undefined,
        }}
      />
    );
  if (place.type === "notifications") {
    const entries: Entry[] = [];
    if (decisions.length)
      entries.push(
        { title: "Awaiting a decision", kind: "section" },
        ...decisions.map((a) => ({
          title: a.question || "Review requested",
          detail: "Needs your feedback",
          status: 2,
          action: () =>
            isGoalExecutionApproval(a)
              ? push({ type: "review", id: a.id })
              : push({ type: "session", run: a.runId }),
        })),
      );
    for (const [n, label] of [
      [2, "Needs attention"],
      [1, "In progress"],
      [0, "Completed"],
    ] as const) {
      const rows = work
        .filter((r) => r.run || r.id.startsWith("pipeline/"))
        .filter((r) => r.status === n)
        .sort((a, b) => b.date.localeCompare(a.date));
      if (rows.length)
        entries.push(
          { title: label, kind: "section" },
          ...rows.map((r) => ({
            title: r.name,
            detail: r.state + " · " + new Date(r.date).toLocaleString(),
            status: n,
            action: () => openWork(r),
          })),
        );
    }
    return (
      <Canvas
        view={{
          ...base,
          heading: "Notifications",
          subtitle: entries.length
            ? "Updates from your cluster"
            : "No updates to show",
          entries,
          message:
            base.message ||
            approvals.snapshot.error ||
            pipelines.snapshot.error,
        }}
      />
    );
  }
  if (place.type === "review") {
    const approval = decisions.find((a) => a.id === place.id);
    return (
      <>
        <Canvas
          view={{
            ...base,
            heading: "Review plan",
            subtitle: approval
              ? approval.question
              : "This plan has been resolved.",
          }}
        />
        {approval && (
          <div className="review-layer">
            <GoalPlanReview
              approval={approval}
              disabled={
                approvals.snapshot.state !== "live" ||
                !!approvals.snapshot.error
              }
            />
          </div>
        )}
      </>
    );
  }
  if (place.type !== "session") return null;
  const entries: Entry[] = [];
  if (subject) {
    entries.push({
      title: subject.title || subject.repository,
      detail: [
        subject.repository,
        subject.conclusion || subject.status,
        subject.sha.slice(0, 8),
      ]
        .filter(Boolean)
        .join(" · "),
    });
    for (const s of subject.stages)
      entries.push({
        title: s.name,
        detail: title(s.status),
        status: statusOf(s.status),
      });
  }
  entries.push(...investigation.entries);
  const groups = [
    ...sectionGroups(getReceipt(), appendDetail, related),
    ...exchanges,
  ].sort((a, b) => a.at - b.at);
  if (entries.length)
    groups.unshift({
      key: "context",
      at: 0,
      label: subject?.title || "Session context",
      entries: entries.splice(0),
    });
  entries.push(...flattenGroups(groups));
  const ids = [place.run, ...state.turns.map((t) => t.runId)].filter(
    (s): s is string => !!s,
  );
  const reviews = decisions.filter(
    (a) => ids.some((id) => sameRow(id, a.runId)) && isGoalExecutionApproval(a),
  );
  const question = activeTurn?.question;
  return (
    <>
      <Canvas
        view={{
          ...base,
          receipt: groups.length
            ? { anchor: groups.at(-1)!.key, passive: true }
            : undefined,
          heading:
            subject?.title ||
            state.conversations.find((c) => c.id === state.selectedId)?.title ||
            "Session",
          subtitle:
            state.loading || state.openingId
              ? "Opening session…"
              : context
                ? (allApps.get(context) ?? title(context))
                : activeTurn
                  ? title(activeTurn.state)
                  : "What would you like to do?",
          entries,
          actions: [
            ...reviews.map((a) => ({
              label: "Review plan",
              invoke: () => push({ type: "review", id: a.id }),
            })),
            ...(context
              ? [
                  {
                    label: allApps.get(context) ?? title(context),
                    invoke: () => push({ type: "context", app: context }),
                  },
                ]
              : []),
            { label: "Apps", invoke: () => push({ type: "apps" }) },
          ],
          message:
            base.message ||
            investigation.error ||
            state.error ||
            state.selectionError ||
            state.snapshotError,
        }}
      />
      {question && (
        <div className="review-layer question">
          <AskQuestion
            question={question}
            onAnswer={(answer) => session.answerQuestion(question, answer)}
          />
        </div>
      )}
    </>
  );
}
createRoot(document.getElementById("root")!).render(
  <RuntimeProvider>
    <Boot />
  </RuntimeProvider>,
);
