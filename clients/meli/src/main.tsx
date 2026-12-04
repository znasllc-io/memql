import {
  MeliFailure,
  InputHint,
  problem,
  messageText,
  type MeliMessage,
} from "./problems";
import type { HistoryCache } from "./runtime/history";
import {
  SuggestedWork,
  suggestionRequestId,
  useWorkSuggestions,
} from "./Suggestions";
import { History, type HiveGoal } from "./runtime/history";
import { CalendarItem, ScheduleWork } from "./WorkCalendar";
import { Settings, workspaceDestinations } from "./Settings";
import { AppPicker } from "./AppPicker";
import { createRoot } from "react-dom/client";
import {
  useCallback,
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
import type { AskActivity } from "./runtime/conversation";
import { WorkSessions } from "./runtime/workSessions";
import { useVoice } from "./runtime/voice";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import { api } from "./data";
import { DailyDirectories, type DirectoryPlace } from "./dailyDirectory";
import { NoticeInbox, type NoticeArea } from "./notifications";
import { Collection, type ReadInput } from "./CollectionSession";
import {
  declaration,
  discoverBrowse,
  initialBrowse,
  localSpec,
  readCommand,
} from "./collection";
import {
  sectionGroups,
  flattenGroups,
  organizeReceipt,
  visibleAskPrompt,
  type ReceiptGroup,
} from "./receipt";
import { contentOf, fieldsOf, rowLabel } from "./scene";
import { Operation } from "./Operation";
import { buildCatalog, directorySearch, operationLabel, type DirectoryPageStep } from "./catalog";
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
import { useInheritedAppearance } from "./appearance";
import { useStageInvestigations } from "./investigations";

import "./style.css";

document.title = productName + " · MemQL";
const fleetAppNames = {
  "kimi-code": "Kimi Code",
  codex: "Codex",
  "claude-code": "Claude Code",
} as const;
const message = (e: unknown) =>
  problem(e, "Meli couldn’t complete this request.");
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
  const { identity: authSource, scope, access, client, accessIssue, reconnect } = useRuntime();
  const accessEpoch = scope.accessKey,
    connection = client.connection,
    request = useMemo(() => api(authSource), [authSource]);
  const directories = useMemo(() => new DailyDirectories(request), [request]);
  const directoryIntent = useRef(0);
  const boundaryScope = JSON.stringify([access.userId, access.role, [...(access.accountIds ?? [])].sort(), accessEpoch]);
  const sessions = useMemo(() => new WorkSessions(client, boundaryScope), [client, boundaryScope]);
  const historyAllowed = scope.readable.includes("app:ask"),
    workAllowed = historyAllowed || scope.readable.includes("app:nexus");
  const runs = useFeed("runs", workAllowed),
    approvals = useFeed("approvals", workAllowed),
    pipelines = useFeed("pipelines", scope.readable.includes("app:pipelines"));
  const appManifests = scope.apps,
    signOut = () =>
      authSource
        .logout()
        .catch((e) =>
          setNote(problem(e, "Meli couldn’t confirm sign-out. Try again.")),
        );
  const historyCache = useMemo<HistoryCache>(
    () => ({ pages: new Map(), maps: new Map() }),
    [accessEpoch],
  );
  const [manual, setManual] = useState<Tool[]>([]),
    [manualError, setManualError] = useState<MeliMessage>(""),
    [note, setNote] = useState<MeliMessage>(""),
    [reading, setReading] = useState(false);
  const liveManual = useRef(manual);
  liveManual.current = manual;
  const pendingWrites = useRef(new Set<string>());
  const [writeVersions, setWriteVersions] = useState<Record<string, number>>({});
  const [start] = useState<Place>(() => ({ type: "time", path: [] })),
    journey = useJourney(start),
    { place } = journey;
  const inheritedAppearance = useInheritedAppearance(
    place.type === "settings" ? undefined : journey.settingsAppearanceOwner,
  );
  const receiptId = sessions.key(place, journey.position);
  const getReceipt = (key = receiptId) => sessions.receipt(key);
  const session = place.type === "session"
    ? sessions.open(receiptId)
    : sessions.find(receiptId) ?? sessions.directory;
  const state = useSyncExternalStore(session.subscribe, session.getSnapshot);
  const inbox = useMemo(() => new NoticeInbox("meli.notices." + JSON.stringify([
    access.userId, access.role, [...(access.accountIds ?? [])].sort(), accessEpoch,
  ]), request), [access, accessEpoch, request]);
  const notices = useSyncExternalStore(inbox.subscribe, inbox.snapshot);
  useEffect(inbox.start, [inbox]);
  const [socketInterrupted, setSocketInterrupted] = useState(false);
  useEffect(() => {
    let delay: ReturnType<typeof setTimeout> | undefined;
    let down = false;
    const off = connection.onStatusChange(({ status }) => {
      if (status === "connected") {
        clearTimeout(delay);
        if (down) inbox.retry();
        down = false;
        setSocketInterrupted(false);
      } else if (!down) {
        down = true;
        delay = setTimeout(() => {
          setSocketInterrupted(true);
          inbox.record(new MeliFailure("The cluster connection was interrupted."), "workspace", "connection");
        }, 2000);
      }
    });
    return () => { clearTimeout(delay); off(); };
  }, [connection, inbox]);
  useEffect(() => {
    if (accessIssue) inbox.record(accessIssue, "workspace");
  }, [inbox, accessIssue]);
  const area: NoticeArea = place.type === "time" ? "hive"
    : ["event", "calendar", "schedule"].includes(place.type) ? "calendar"
    : ["session", "review", "goal", "suggestions"].includes(place.type) ? "work"
    : place.type === "notifications" ? "notifications" : "apps";
  const reportNotice = useCallback((failure: MeliFailure) => {
    if (!failure.errorId && (connection.status !== "connected" || navigator.onLine === false))
      inbox.record(new MeliFailure("The cluster connection was interrupted."), "workspace", "connection");
    else inbox.record(failure, area);
  }, [inbox, area, connection]);
  const inference = useFeed(
    "inference",
    historyAllowed && place.type === "session",
  );
  const facts = inference.snapshot.rows[0];
  const fleetApps =
    facts?.appEligible === true && Array.isArray(facts.runnableApps)
      ? facts.runnableApps.filter(
          (id): id is keyof typeof fleetAppNames =>
            typeof id === "string" && Object.hasOwn(fleetAppNames, id),
        )
      : [];
  const [route, setRoute] = useState<{ place: Place; app: string }>();
  const selectedApp = route?.place === place ? route.app : "";
  const suggestions = useWorkSuggestions(
    request,
    historyAllowed &&
      (place.type === "session" || place.type === "suggestions"),
  );
  const alive = useRef(true),
    op = useRef<AbortController | null>(null),
    current = useRef(place);
  current.current = place;
  const activeSubmission = useRef("");
  const turnAnchors = useRef(new Map<string,string>());
  const initiatingVisit = useRef<Place | undefined>(undefined);
  const reader = useRef<ReadInput | null>(null);
  const allowedReads = new Set(
    manual.filter((t) => t.kind === "query").map((t) => t.app + "/" + t.name),
  );
  for (const r of sessions.receipts.values()) r.prune(allowedReads);

  const handled = useRef(new Set<string>());
  useEffect(() => {
    alive.current = true;
    sessions.activate();
    return () => {
      alive.current = false;
      op.current?.abort();
      sessions.dispose();
    };
  }, [sessions]);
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
      const opened = session.getSnapshot();
      if (!opened.selectedId && !opened.loading && !opened.busy) {
        if (place.id) void session.select(place.id);
        else if (place.run) void session.openWork(place.run);
      }
    }
  }, [place, session]);
  const seenKey =
    "contour.events." + JSON.stringify([access?.userId, access?.accountIds]);
  const [seenAt, markSeen] = useState(() => {
    try {
      return Number(localStorage.getItem(seenKey)) || 0;
    } catch {
      return 0;
    }
  });
  const allApps = useMemo(() => {
    const available = new Map(appManifests.map((a) => [a.id, a.name]));
    for (const t of manual)
      if (!available.has(t.app)) available.set(t.app, title(t.app));
    return available;
  }, [appManifests, manual]);
  const calendarAllowed = scope.readable.includes("app:calendar");
  const canSchedule =
    calendarAllowed &&
    manual.some(
      (t) =>
        t.app === "calendar" &&
        ((t.name === "createCalendarEvent" && t.kind === "mutation") ||
          (t.name === "calendarCreate" && t.kind === "tool")),
    );
  const openCell = (row: HiveGoal) => {
    if (row.surface) push({ type: row.surface, goalId: row.id });
    else if (historyAllowed && (row.session || row.run))
      push({ type: "session", id: row.session, run: row.run, goalId: row.id });
    else push({ type: "goal", row });
  };
  const appFor = (app?: string) => (app && allApps.has(app) ? app : undefined);
  const activeTurn = state.turns.at(-1),
    agentApp = activeTurn?.activity
      .slice()
      .reverse()
      .map((a) => appFor(a.app))
      .find(Boolean);
  useEffect(() => {
    if (activeTurn?.error instanceof MeliFailure &&
        activeSubmission.current === activeTurn.id)
      inbox.record(activeTurn.error, "work");
  }, [activeTurn?.id, activeTurn?.error, inbox]);
  function changeDirectory(next: Place) {
    if ((place.type !== "settings" && place.type !== "apps") || next.type !== place.type) return;
    journey.replace(place, next, true);
    if (next.searches && next.searches !== place.searches) {
      void directories.save(next).catch(e => {
        if (alive.current) setNote(problem(e, "Meli couldn’t save your place in this session."));
      });
    }
  }
  const settingsSearch = place.type === "settings" ? directorySearch(
    place, changeDirectory,
    allApps.has("settings") ? workspaceDestinations : undefined,
  ) : undefined;
  const context =
    place.type === "context" ||
    place.type === "operation" ||
    place.type === "collection" ||
    place.type === "result"
      ? place.app
      : settingsSearch?.destination === "workspace" ? "settings"
      : place.type === "session"
        ? agentApp || place.context
        : undefined;
  async function openDirectory(next: DirectoryPlace, intent: number) {
    setReading(true);
    try {
      const { directory, refreshed } = await directories.open(next.type, next.goalId);
      if (!alive.current || directoryIntent.current !== intent || current.current !== place) return;
      historyCache.overviewUpdated = 0;
      sessions.receipt(directory.receiptId!).conversationId = directory.receiptId;
      journey.push(directory, undefined, refreshed);
    } catch (e) {
      if (alive.current && directoryIntent.current === intent && current.current === place)
        setNote(problem(e, "Meli couldn’t open this daily session. Try opening it again."));
    } finally {
      if (alive.current && directoryIntent.current === intent) setReading(false);
    }
  }
  function push(next: Place) {
    const intent = ++directoryIntent.current;
    if (place.type === "session" && next.type !== "session") {
      const previous = state.turns.at(-1);
      if (previous) {
        sessions.interrupt(receiptId, previous.id);
        (journey.position.conversationDepartures ??= new Set()).add(previous.id);
      }
    }
    if (next.type === "settings" || next.type === "apps") {
      // Appearance and app discovery remain available to an account without personal work access.
      if (!historyAllowed && !next.goalId) journey.push(next);
      else void openDirectory(next, intent);
      return;
    }
    if (
      !next.receiptId &&
      ["context", "operation", "result"].includes(next.type)
    )
      journey.push({ ...next, receiptId });
    else journey.push(next);
  }
  function fresh(
    options: Pick<
      Extract<Place, { type: "session" }>,
      "context" | "draftSeed" | "focusComposer"
    > = {},
  ) {
    push({ type: "session", ...options });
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
      name: s.title || "Work",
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
  const directoryPager = useRef<DirectoryPageStep | null>(null);
  const registerDirectoryPager = useCallback((step: DirectoryPageStep | null) => {
    directoryPager.current = step;
  }, []);
  function openOperation(tool: Tool) {
    if (!browseTool(tool)) push({ type: "operation", app: tool.app, tool: tool.name });
  }
  const catalog =
    place.type === "apps" || place.type === "context"
      ? buildCatalog(
          place, allApps, manual,
          (next) => {
            if (place.type === "apps" && next.type === "apps")
              changeDirectory(next);
            else push(next);
          },
          openOperation,
          (direction, count) => directoryPager.current?.(direction, count) ?? false,
          offset => {
            if (place.type === "context") journey.replace(place, { ...place, start: offset }, true);
          },
        )
      : undefined;
  function input(words: string) {
    if (catalog?.input(words)) return;
    if (settingsSearch?.input(words, directoryPager.current ?? undefined)) return;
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
      setNote(
        state.busy
          ? "Wait for the current request to finish."
          : "Opening work…",
      );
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
    const target = sessions.open(receiptId);
    let destination = place;
    const requestId = crypto.randomUUID();
    if (place.type !== "session" || journey.position.conversationWindow?.last) {
      const linked = getReceipt().conversationId;
      if (linked && linked !== target.getSnapshot().selectedId) {
        await target.select(linked);
        if (current.current !== place || target.getSnapshot().selectedId !== linked) return;
      }
      destination = { type: "session", id: linked, context, receiptId };
      const previous = target.getSnapshot().turns.at(-1);
      if (previous) {
        sessions.interrupt(receiptId, previous.id);
        journey.continueConversation(destination, previous.id, requestId);
      } else push(destination);
    }
    if (
      !target.send(
        prompt,
        context ?? null,
        requestId,
        undefined,
        selectedApp ? "app:" + selectedApp : undefined,
      )
    )
      setNote(new MeliFailure("The agent could not start this request."));
    else {
      activeSubmission.current = target.getSnapshot().turns.at(-1)?.id ?? "";
      initiatingVisit.current = destination;
      setRoute(undefined);
    }
  }
  const voice = useVoice(client, input),
    transcript = voice.partial;
  // Only a user submitting the currently visible form can invoke a direct write.
  // Chat activity and layout generation cannot enter this path.
  async function submitForm(tool: Tool, args: Data) {
    if (current.current !== place || place.type !== "operation" ||
        place.app !== tool.app || place.tool !== tool.name) return;
    const authorized = liveManual.current.find(t =>
      t.name === tool.name && t.app === tool.app && t.kind === tool.kind);
    if (!authorized || authorized.directAction !== tool.directAction ||
        JSON.stringify(authorized.input) !== JSON.stringify(tool.input)) {
      throw new InputHint("This operation has changed. Reopen it to continue.");
    }
    if (authorized.kind !== "mutation" || !authorized.directAction) return operate(authorized, args);
    const key = JSON.stringify([receiptId, tool.app, tool.name]);
    if (pendingWrites.current.has(key)) throw new InputHint("This change is already in progress.");
    const form = journey.position.operation;
    const submittedValues = form?.values;
    pendingWrites.current.add(key);
    try {
      const data = await request("/utcp/tools/" + encodeURIComponent(authorized.name), "POST", args);
      if (!alive.current) return;
      if (form && form.values === submittedValues) form.values = {};
      // Refresh reads when the user returns to this app, including reads earlier in the rail.
      setWriteVersions(versions => ({ ...versions, [tool.app]: (versions[tool.app] ?? 0) + 1 }));
      if (current.current !== place) return;
      push({
        type: "result", app: tool.app, tool: tool.name, directAction: authorized.directAction,
        data, schema: authorized.output, label: operationLabel(authorized), path: "root",
      });
    } finally {
      pendingWrites.current.delete(key);
    }
  }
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
        const name = model.relation?.field ?? operationLabel(tool);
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
          label: operationLabel(tool),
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
    // Only the originating visit may follow a live agent action. A saved
    // transcript still exposes its actions as buttons when the user returns.
    if (initiatingVisit.current !== place) {
      initiatingVisit.current = undefined;
      return;
    }
    if (
      place.type !== "session" ||
      !activeTurn || activeTurn.id !== activeSubmission.current ||
      state.loading ||
      state.openingId ||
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
            (item.phase === "completed" &&
              manual.some((t) => t.kind === "query" && t.name === item.name))),
      );
    if (a && !handled.current.has(a.id) && (activeTurn.answer || activeTurn.acknowledgement || !state.busy)) {
      const turnKey = "turn-" + activeTurn.id;
      const timer = window.setTimeout(() => {
        if (current.current !== place || handled.current.has(a.id)) return;
        const visibleGroup = journey.position.receipt?.group;
        if (visibleGroup && visibleGroup !== (turnAnchors.current.get(turnKey) ?? turnKey)) return;
        handled.current.add(a.id);
        activity(a);
      }, window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ? 0 : 500);
      return () => window.clearTimeout(timer);
    }
  }, [activeTurn, place, manual, state.busy, state.loading, state.openingId]);
  const notif = (failure?: MeliFailure) => {
    const notice = failure ? inbox.record(failure, "work") : undefined;
    const at = Date.now();
    markSeen(at);
    try {
      localStorage.setItem(seenKey, String(at));
    } catch {}
    if (place.type !== "notifications" || notice) push({ type: "notifications", notice });
  };
  useEffect(() => {
    const last = notices[0]?.at;
    if (place.type !== "notifications" || !last || last <= seenAt) return;
    markSeen(last);
    try { localStorage.setItem(seenKey, String(last)); } catch {}
  }, [place.type, notices, seenAt, seenKey]);
  const newEvents =
    notices.filter(n => n.at > seenAt).length +
    decisions.filter((a) => Date.parse(a.requestedAt || a.createdAt) > seenAt)
      .length +
    ledger.filter((r) => r.finishedAt && Date.parse(r.finishedAt) > seenAt)
      .length +
    pipelineRows.filter(
      (p) => p.finishedAt && Date.parse(p.finishedAt) > seenAt,
    ).length;
  const base: CanvasView = {
    key: journey.viewKey,
    draftSeed: place.type === "session" ? place.draftSeed : undefined,
    focusComposer:
      place.type === "session" && place.focusComposer && !state.turns.length,
    position: journey.position,
    journeyRail: journey.rail,
    appearance: inheritedAppearance,
    heading: "",
    activity:
      voice?.state.phase === "listening" || state.busy || reading
        ? 1
        : place.type === "session" && activeTurn?.state === "error"
          ? 2
          : 0,
    trail: context
      ? (allApps.get(context) ?? title(context))
      : undefined,
    ask:
      historyAllowed || manual.some((t) => !!t.collection) ? input : undefined,
    locked: !connection || state.busy || state.loading || !!state.openingId,
    hiveHome:
      place.type === "time" && !place.path.length && !place.allCells
        ? undefined
        : {
            label: "Your Hive",
            invoke: () => push({ type: "time", path: [] }),
          },
    viewNotifications: notif,
    reportNotice,
    badge: newEvents,
    menu: [
      ...(place.type === "session"
        ? fleetApps.map((app) => {
            const name = fleetAppNames[app];
            return {
              label: "Use " + name + " for next request",
              invoke: () => {
                setRoute({ place, app });
                setNote(name + " will handle your next request through Fleet.");
              },
            };
          })
        : []),
      ...(selectedApp
        ? [
            {
              label: "Use automatic routing",
              invoke: () => {
                setRoute(undefined);
                setNote("");
              },
            },
          ]
        : []),
      {
        label: "Today’s work",
        invoke: () => push({ type: "time", path: today() }),
      },
      { label: "Your Hive", invoke: () => push({ type: "time", path: [] }) },
      ...(calendarAllowed
        ? [
            {
              label: "Work calendar",
              invoke: () =>
                push({
                  type: "time",
                  path: place.type === "time" ? place.path : today().slice(0, 2),
                  week: place.type === "time" ? place.week : undefined,
                  presentation: "calendar",
                }),
            },
          ]
        : []),
      { label: "Available apps", invoke: () => push({ type: "apps" }) },
      ...(historyAllowed
        ? [
            {
              label: "Suggested work",
              invoke: () => push({ type: "suggestions" }),
            },
          ]
        : []),
      ...(historyAllowed
        ? [{ label: "Start work", invoke: () => fresh() }]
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
    message: note || voice?.state.problem?.message,
    draftHint: transcript || (voice?.state.phase === "listening"
      ? "Listening · tap the microphone to send"
      : undefined),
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
  const receipt = getReceipt();
  const thread = receipt.conversationId || receiptId;
  const turnWindow = journey.position.conversationWindow;
  const first = turnWindow?.first ? state.turns.findIndex(t => t.id === turnWindow.first) : 0;
  const last = turnWindow?.last ? state.turns.findIndex(t => t.id === turnWindow.last) : state.turns.length - 1;
  const turnsForReceipt = place.type === "session" && first >= 0 && last >= first
    ? state.turns.slice(first, last + 1) : [];
  const turns = turnsForReceipt.map((turn, i) => {
    const prior = turnsForReceipt[i - 1];
    const prompt = visibleAskPrompt(turn.prompt);
    const startsSegment = !!prior && (receipt.interruptedAfter.has(prior.id) || !!prior.approvalId ||
      prior.activity.some(a => a.kind === "action" && a.navigate) || prompt.selectedRecord);
    return { turn, text: prompt.text, startsSegment };
  });
  const exchanges: ReceiptGroup[] = turns.flatMap(({turn: t, text, startsSegment}, index) => {
    const rows: Entry[] = [];
    if (t.prompt)
      rows.push({
        title: text,
        detail: "You",
        speaker: "You",
        kind: "utterance",
      });
    if (t.answer || t.error || t.acknowledgement)
      rows.push({
        title: t.error
          ? messageText(t.error)
          : t.answer || t.acknowledgement || "",
        failure: t.error instanceof MeliFailure ? t.error : undefined,
        detail: productName,
        speaker: "Meli",
        kind: "answer",
      });
    if (!t.answer && t.workTitle)
      rows.push({ title: t.workTitle, detail: t.workStatus || t.state });
    const actions: Entry[] = [];
    for (const a of t.activity) {
      if (a.kind !== "action" || !a.name) continue;
      const app = appFor(a.app);
      if (a.app && !app) continue;
      const name = a.name === "run_query" && typeof a.arguments?.name === "string" ? a.arguments.name : a.name;
      const tool = manual.find(tool => tool.name === name && (!app || tool.app === app));
      if (!app && !tool) continue;
      actions.push({
        title: tool ? operationLabel(tool) : title(a.name),
        detail: [a.app, a.phase].filter(Boolean).join(" · "),
        action: () => activity(a),
      });
    }
    const at = Date.parse(t.startedAt) || 0;
    // A reopened transcript has the original authorized activity journal even
    // when its result page is no longer in browser history.
    const activityStop = actions.length > 0 && turns[index + 1]?.startsSegment &&
      !journey.position.conversationDepartures?.has(t.id);
    return [{
      key: "turn-" + t.id,
      at,
      label: "Conversation",
      conversation: thread,
      startsSegment,
      entries: activityStop ? rows : [...rows, ...actions],
    }, ...(activityStop ? [{key: "activity-" + t.id, at, label: "Work activity", entries: actions}] : [])];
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
    const tool = manual.find(t => t.app === place.app && t.name === place.tool &&
      (place.directAction ? t.kind === "mutation" && t.directAction === place.directAction : t.kind === "query"));
    if (!allApps.has(place.app) || !tool)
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
        catalogLabel={operationLabel(tool)}
        key={base.key}
        place={place}
        request={request}
        view={base}
        open={(next) => {
          if (
            next.type === "result" && !place.directAction &&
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
        request={request}
        open={push}
        authorityKey={JSON.stringify([scope.userId, accessEpoch, tool.kind === "query" ? writeVersions[tool.app] : undefined])}
        submit={(args) => submitForm(tool, args)}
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
  if (place.type === "suggestions")
    return (
      <SuggestedWork
        view={base}
        store={suggestions}
        selection={place.selection}
        canWork={historyAllowed && !state.busy}
        open={(id) => push({ type: "suggestions", selection: id })}
        schedule={
          canSchedule
            ? (s) =>
                push({
                  type: "schedule",
                  name: s.title,
                  notes: s.prompt,
                  startsAt: s.suggestedFor,
                  suggestionId: s.id,
                })
            : undefined
        }
        start={async (s) => {
          if (!historyAllowed || session.getSnapshot().busy)
            throw new InputHint("Wait for the current request to finish.");
          const id = await suggestionRequestId(s.id);
          if (current.current !== place || !alive.current) return;
          const receiptId = "suggestion/" + s.id;
          const target = sessions.open(receiptId);
          if (
            !target.send(s.prompt, null, id, () => void suggestions.used(s.id))
          )
            throw Error("Meli could not start this work.");
          activeSubmission.current = id;
          const destination: Place = { type: "session", receiptId };
          initiatingVisit.current = destination;
          push(destination);
        }}
      />
    );
  const dismissUtility = () => {
    if (journey.canGoBack) journey.back();
    else journey.replace(place, { type: "time", path: [] });
  };
  if (place.type === "apps" && catalog?.directory)
    return (
      <AppPicker
        workGoalId={place.goalId}
        key={base.key}
        view={{
          ...base,
          ...catalog.view,
          message: base.message || manualError,
          secondaryActions: [{ label: "Settings", invoke: () => push({ type: "settings" }) }],
        }}
        apps={allApps}
        tools={manual}
        directory={catalog.directory}
        accessKey={JSON.stringify([scope.userId, accessEpoch])}
        register={registerDirectoryPager}
        request={request}
        receiptId={receiptId}
        cancel={dismissUtility}
        save={(app) => {
          if (!allApps.has(app)) return;
          if (app === "settings") push({ type: "settings" });
          else push({ type: "context", app, receiptId });
        }}
      />
    );
  if (catalog) {
    const startHere =
      place.type === "context" && historyAllowed && allApps.has(place.app)
        ? [
            {
              label: "Start work here",
              invoke: () => fresh({ context: place.app }),
            },
          ]
        : [];
    return (
      <Canvas
        view={{
          ...base,
          ...catalog.view,
          actions: [...(catalog.view.actions ?? []), ...startHere],
          message: base.message || manualError,
        }}
      />
    );
  }
  if (place.type === "settings" && settingsSearch)
    return (
      <Settings
        workGoalId={place.goalId}
        key={base.key}
        view={{
          ...base,
          secondaryActions: [{ label: "Apps", invoke: () => push({ type: "apps" }) }],
          message: base.message || (settingsSearch.destination ? manualError : ""),
        }}
        search={settingsSearch}
        accessKey={JSON.stringify([scope.userId, accessEpoch])}
        register={registerDirectoryPager}
        request={request}
        receiptId={receiptId}
        dismiss={dismissUtility}
        workspace={allApps.has("settings") ? {
          tools: manual,
          select: openOperation,
          startWork: historyAllowed ? () => fresh({ context: "settings" }) : undefined,
        } : undefined}
      />
    );
  if (place.type === "event" || place.type === "schedule") {
    if (!calendarAllowed || (place.type === "schedule" && !canSchedule))
      return (
        <Canvas view={{
          ...base,
          heading: "Calendar unavailable",
          subtitle: "You do not have access to this calendar action.",
        }} />
      );
    if (place.type === "event")
      return (
        <CalendarItem
          row={place.row}
          view={base}
          push={push}
          request={request}
          open={workAllowed ? openCell : undefined}
          startWork={
            historyAllowed
              ? (draft) => fresh({ context: "calendar", draftSeed: draft })
              : undefined
          }
        />
      );
    return (
      <ScheduleWork
        key={base.key}
        place={place}
        view={base}
        client={client}
        onScheduled={suggestions.used}
        saved={(day) =>
          journey.replace(place, {
            type: "time",
            path: day.split("-"),
            presentation: "calendar",
          })
        }
      />
    );
  }
  if (place.type === "time" || place.type === "calendar")
    return (
      <History
        request={request}
        cache={historyCache}
        hasWorkAccess={workAllowed}
        place={place.type === "time" ? place : {
          type: "time", path: (place.day || place.month).split("-"), presentation: "calendar",
        }}
        view={base}
        push={push}
        startGoal={
          historyAllowed ? () => fresh({ focusComposer: true }) : undefined
        }
        calendarAllowed={calendarAllowed}
        canSchedule={canSchedule}
        open={openCell}
      />
    );
  if (place.type === "goal")
    return (
      <Canvas
        view={{
          ...base,
          heading: place.row.name,
          wrapHeading: true,
          trail: "Hive   ›   Work cell",
          entries: [
            {
              title: "Work status",
              detail: title(place.row.state) || "Unknown",
              status: place.row.status,
            },
            {
              title: "Started",
              detail: new Date(place.row.date).toLocaleString(),
            },
          ],
          ask: undefined,
          voice: undefined,
        }}
      />
    );
  if (place.type === "notifications") {
    const entries: Entry[] = [];
    if (notices.length) {
      entries.push({ title: "Workspace notices", kind: "section" });
      const selected = notices.find(n => n.delivery === place.notice);
      for (const n of selected ? [selected, ...notices.filter(n => n !== selected)] : notices)
        entries.push({
          title: n.message,
          detail: [title(n.area), new Date(n.at).toLocaleString(), n.errorId ? "Error ID " + n.errorId : "Awaiting support reference"].join(" · "),
          status: 2,
        });
    }
    if (decisions.length)
      entries.push(
        { title: "Awaiting a decision", kind: "section" },
        ...decisions.map((a) => ({
          title: a.question || "Review requested",
          detail: "Needs your feedback",
          status: 2,
          action: () => push({ type: "session", run: a.runId, reviewId: a.id }),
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
          actions: socketInterrupted || accessIssue
            ? [{ label: socketInterrupted ? "Reconnect" : "Retry access check", invoke: reconnect }]
            : undefined,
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
  const groups: ReceiptGroup[] = sectionGroups(getReceipt(), appendDetail, related);
  if (entries.length)
    groups.unshift({
      key: "context",
      at: 0,
      label: subject?.title || "Work context",
      entries: entries.splice(0),
    });
  const workLoaded = place.id
    ? sameRow(state.selectedId ?? "", place.id)
    : !place.run || state.turns.some((t) => sameRow(t.runId ?? "", place.run!));
  const ids = [
    place.run,
    ...(workLoaded ? turnsForReceipt.map((t) => t.runId) : []),
  ].filter((s): s is string => !!s);
  const reviews = approvals.snapshot.rows.map(approvalFromRow).filter(
    (a) => ids.some((id) => sameRow(id, a.runId)) && isGoalExecutionApproval(a),
  );
  for (const approval of reviews) {
    const key = "review-" + approval.id;
    groups.push({
      key,
      at:
        Date.parse(approval.requestedAt || approval.createdAt) ||
        exchanges.at(-1)?.at || groups.at(-1)?.at ||
        0,
      label: "Plan review",
      entries: approval.decision ? [{
        title: approval.question || "Plan review",
        detail: title(approval.decision),
      }] : [
        {
          title: "",
          inline: {
            id: key,
            content: (
              <GoalPlanReview
                approval={approval}
                disabled={
                  approvals.snapshot.state !== "live" ||
                  !!approvals.snapshot.error
                }
              />
            ),
          },
        },
      ],
    });
  }
  const question = workLoaded && !turnWindow?.last ? activeTurn?.question : undefined;
  if (question) {
    const key = "question-" + question.id;
    groups.push({
      key,
      at: Math.max(groups.at(-1)?.at ?? 0, exchanges.at(-1)?.at ?? 0),
      label: "Your feedback",
      entries: [
        {
          title: "",
          inline: {
            id: key,
            content: (
              <AskQuestion
                question={question}
                reportNotice={reportNotice}
                onAnswer={(answer) => session.answerQuestion(question, answer)}
              />
            ),
          },
        },
      ],
    });
  }
  const minTime = turnWindow?.first ? exchanges.at(0)?.at ?? Infinity : -Infinity;
  const maxTime = turnWindow?.last ? Date.parse(state.turns[last + 1]?.startedAt ?? "") || Infinity : Infinity;
  // Turn membership is by immutable ID. Timestamps are only needed for
  // separately recorded results and reviews, where equal times are possible.
  const timeline = organizeReceipt([...exchanges, ...groups.filter(g => g.at >= minTime && g.at < maxTime)]);
  turnAnchors.current = timeline.anchors;
  entries.push(...flattenGroups(timeline.groups));
  const visibleReviews = reviews.filter(a => timeline.anchors.has("review-" + a.id));
  const shownReview = visibleReviews.find(a => a.id === place.reviewId) ?? visibleReviews.filter(approvalIsPending).at(-1);
  const goalTurn = place.goalId
    ? [...turnsForReceipt]
        .reverse()
        .find((turn) => sameRow(turn.goalId || "", place.goalId!))
    : undefined;
  const submittedTurn = initiatingVisit.current === place && activeTurn?.id === activeSubmission.current
    ? activeTurn : undefined;
  const shownTurn = turnsForReceipt.at(-1);
  const retryTurn = goalTurn ?? shownTurn;
  const savedTitle = state.conversations.find(
    (c) => c.id === state.selectedId,
  )?.title;
  const hasWork = !!(
    place.id ||
    place.run ||
    place.goalId ||
    state.selectedId ||
    activeTurn
  );
  return (
    <>
      <Canvas
        view={{
          ...base,
          receipt: timeline.groups.length
            ? {
                anchor: shownReview
                  ? "review-" + shownReview.id
                  : (submittedTurn && timeline.anchors.get("turn-" + submittedTurn.id)) ||
                    (goalTurn && timeline.anchors.get("turn-" + goalTurn.id)) || timeline.groups.at(-1)!.key,
                thread,
                continuations: timeline.continuations,
                submission: submittedTurn?.id,
                passive: !submittedTurn,
              }
            : undefined,
          wrapHeading: true,
          heading:
            goalTurn?.workTitle ||
            shownTurn?.workTitle ||
            subject?.title ||
            savedTitle ||
            (hasWork ? "Work" : "New work"),
          subtitle:
            state.loading || state.openingId
              ? "Opening work…"
              : context
                ? (allApps.get(context) ?? title(context))
                : shownTurn
                  ? title(shownTurn.state)
                  : "What would you like Meli to do?",
          entries,
          actions: [
            ...(retryTurn?.canRetryPlanning
              ? fleetApps.map((app) => ({
                  label: "Retry planning with " + fleetAppNames[app],
                  disabled: state.busy,
                  invoke: () =>
                    void session.retryPlanning(retryTurn, "app:" + app),
                }))
              : []),
            ...(context
              ? [
                  {
                    label: allApps.get(context) ?? title(context),
                    invoke: () => push({ type: "context", app: context }),
                  },
                ]
              : []),
            ...(suggestions.feed?.enabled &&
            suggestions.feed.suggestions.length &&
            !question &&
            !reviews.some(approvalIsPending)
              ? [
                  {
                    label:
                      "Suggested work · " + suggestions.feed.suggestions.length,
                    invoke: () => push({ type: "suggestions" }),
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
    </>
  );
}
createRoot(document.getElementById("root")!).render(
  <RuntimeProvider>
    <Boot />
  </RuntimeProvider>,
);
