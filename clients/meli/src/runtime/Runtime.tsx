import { MeliFailure, problem, temporaryFailure, type MeliMessage } from "../problems";
import {
  createContext,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import {
  Connection,
  type AccessSummary,
} from "@znasllc-io/memql-sdk-core/transport";
import { Canvas } from "../Canvas";
import { productName } from "../identity";
import {
  Identity,
  authorize,
  settings,
  sessionChangeKey,
  type Settings,
} from "./identity";
import { MeliClient, sameRow } from "./client";
import { ScopedIdentity, readCatalog, type Scope } from "./access";
interface Runtime {
  identity: ScopedIdentity;
  config: Settings;
  client: MeliClient;
  access: AccessSummary;
  scope: Scope;
  accessIssue?: MeliFailure;
  reconnect: () => void;
}
const Current = createContext<Runtime | null>(null);
export function useRuntime() {
  const v = useContext(Current);
  if (!v) throw Error("Meli needs a signed-in workspace.");
  return v;
}
export function RuntimeProvider({ children }: { children: ReactNode }) {
  const [identity] = useState(() => new Identity()),
    [v, set] = useState<Runtime | null>(null),
    [cfg, configure] = useState<Settings | null>(null),
    [status, phase] = useState<MeliMessage>("Connecting to your cluster…"),
    [signedOut, out] = useState(false),
    [attempt, retry] = useState(0);
  useEffect(() => {
    let live = true,
      connection: Connection | undefined,
      bound: ScopedIdentity | undefined,
      last: Scope | undefined,
      loading = false;
    const ctrl = new AbortController();
    function drop() {
      bound?.close();
      connection?.close();
      connection = undefined;
      bound = undefined;
      last = undefined;
      if (live) set(null);
    }
    function restart() {
      if (!live) return;
      drop();
      retry((n) => n + 1);
    }
    const onStorage = (event: StorageEvent) => {
      if (event.key === sessionChangeKey || event.key === null) restart();
    };
    const load = async () => {
      if (loading || !live) return;
      loading = true;
      try {
        const config = await settings();
        if (!live) return;
        configure(config);
        await identity.complete();
        // Initial admission (also after an account change) resolves the current
        // cookie. A live workspace can check standing and scope with its valid
        // bearer; the server checks both on every catalog read.
        const token = last ? await identity.bearer() : await identity.refresh();
        if (!live) return;
        if (!token) {
          drop();
          out(true);
          phase("Sign in to your workspace.");
          return;
        }
        const scope = await readCatalog(identity, ctrl.signal);
        if (!live) return;
        if (
          last &&
          (!sameRow(last.userId, scope.userId) ||
            last.accessKey !== scope.accessKey)
        )
          drop();
        for (let pass = 0; pass < 2; pass++) {
          if (!connection) {
            const credentials = new ScopedIdentity(
              identity,
              scope,
              token,
              restart,
            );
            const socket = await Connection.dial({
              endpoint: config.wsUrl,
              clientId: "memql-meli",
              sdkName: "meli",
              auth: { bearer: token, onTokenExpired: credentials.refresh },
              reconnect: { enabled: true },
            });
            if (!live) {
              credentials.close();
              socket.close();
              return;
            }
            bound = credentials;
            connection = socket;
          }
          const access = await connection.query.getMyAccess({
            signal: ctrl.signal,
          });
          if (!live) return;
          if (!access?.userId || !sameRow(scope.userId, access.userId)) {
            drop();
            continue;
          }
          const client = new MeliClient(connection),
            credential = bound!;
          last = scope;
          out(false);
          set((old) =>
            old &&
            old.client.connection === connection &&
            old.access.userId === access.userId &&
            old.access.role === access.role &&
            JSON.stringify(old.access.accountIds) ===
              JSON.stringify(access.accountIds) &&
            JSON.stringify(old.scope) === JSON.stringify(scope)
              ? (old.accessIssue ? { ...old, accessIssue: undefined } : old)
              : { identity: credential, config, client, scope, access, reconnect: () => { connection?.retryNow(); void load(); } },
          );
          return;
        }
        throw Error(
          "Your cluster and identity sessions changed. Reconnect to continue.",
        );
      } catch (e) {
        if (live) {
          if (last && temporaryFailure(e)) {
            // Socket health comes from the SDK. A failed catalog, identity or
            // access check says nothing about an otherwise working transport.
            if (connection?.status === "connected") {
              const accessIssue = new MeliFailure("Meli couldn’t refresh workspace access.", e);
              set(old => old && (old.accessIssue && (old.accessIssue.errorId || !accessIssue.errorId)
                ? old : { ...old, accessIssue }));
            }
            return;
          }
          drop();
          out(true);
          phase(problem(e, "Meli couldn’t connect to your workspace."));
        }
      } finally {
        loading = false;
      }
    };
    const refresh = () => void load();
    refresh();
    const interval = setInterval(() => {
      if (!document.hidden) refresh();
    }, 60000);
    const resume = () => {
      if (document.hidden) return;
      if (connection?.status === "reconnecting") connection.retryNow();
      refresh();
    };
    window.addEventListener("online", resume);
    window.addEventListener("focus", resume);
    window.addEventListener("pageshow", resume);
    document.addEventListener("visibilitychange", resume);
    window.addEventListener("storage", onStorage);
    return () => {
      live = false;
      ctrl.abort();
      clearInterval(interval);
      drop();
      window.removeEventListener("online", resume);
      window.removeEventListener("focus", resume);
      window.removeEventListener("pageshow", resume);
      document.removeEventListener("visibilitychange", resume);
      window.removeEventListener("storage", onStorage);
    };
  }, [identity, attempt]);
  const actions = [
    ...(signedOut && cfg
      ? [
          {
            label: "Sign in",
            invoke: () =>
              void authorize(cfg).catch((e) =>
                phase(problem(e, "Meli couldn’t start sign-in.")),
              ),
          },
        ]
      : []),
    { label: "Reconnect", invoke: () => retry((n) => n + 1) },
  ];
  return v ? (
    <Current.Provider value={v}>{children}</Current.Provider>
  ) : (
    <Canvas
      view={{
        heading: productName,
        key: "identity",
        subtitle: typeof status === "string" ? status : undefined,
        message: typeof status === "string" ? undefined : status,
        actions,
      }}
    />
  );
}
export function useFeed(
  operation: "runs" | "approvals" | "pipelines" | "pipeline" | "inference",
  enabled: boolean,
  id = "",
) {
  const { client, scope } = useRuntime();
  const [state, set] = useState<{
    rows: Record<string, unknown>[];
    cursor: string;
    error: MeliMessage;
    state: string;
  }>({ rows: [], cursor: "", error: "", state: "seeding" });
  const pending = useRef<AbortController | null>(null);
  const read = useMemo(
    () =>
      async (cursor = "") => {
        if (!enabled || pending.current) return;
        const c = new AbortController();
        pending.current = c;
        try {
          const result =
            operation === "pipeline"
              ? await client.read(
                  "pipeline",
                  { runId: id },
                  { signal: c.signal },
                )
              : await client.read(
                  operation,
                  {},
                  { signal: c.signal, ...(cursor ? { cursor } : {}) },
                );
          if (!c.signal.aborted)
            set((old) => ({
              rows: cursor
                ? [
                    ...new Map(
                      [...old.rows, ...result.rows].map((r) => [r.id, r]),
                    ).values(),
                  ]
                : result.rows,
              cursor: result.cursor === cursor ? "" : result.cursor,
              state: "live",
              error: "",
            }));
        } catch (e) {
          if (!c.signal.aborted)
            set(old => ({
              ...old,
              state: "error",
              error: problem(e, "Meli couldn’t load these updates."),
            }));
        } finally {
          if (pending.current === c) pending.current = null;
        }
      },
    [client, operation, enabled, id, scope.accessKey],
  );
  useEffect(() => {
    set({
      rows: [],
      cursor: "",
      state: enabled ? "seeding" : "live",
      error: "",
    });
    if (!enabled) return;
    void read();
    const timer = setInterval(() => {
      if (!document.hidden) void read();
    }, 20000);
    return () => {
      clearInterval(timer);
      pending.current?.abort();
      pending.current = null;
    };
  }, [read, enabled]);
  return {
    snapshot: state,
    hasMore: !!state.cursor,
    loadMore: () => (state.cursor ? read(state.cursor) : undefined),
  };
}
