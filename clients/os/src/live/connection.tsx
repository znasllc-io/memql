// The shell's ONE sdk-core Connection (spec D7). Dialed after sign-in at
// the edge's same-origin bridge (`/_memql/ws` -- the OS is served by
// component/edge exactly like the portal, so the cluster is always the
// origin that served the bundle: no endpoint config, no CORS). The SDK
// owns reconnect, resubscription and bearer rotation; this provider only
// renders status and hands out the live handles.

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
  type ConnectionAuth,
  type ConnectionStatus,
} from "@znasllc-io/memql-sdk-core/client";

import type { OsAuthSource } from "../auth/source";
import { ConnectionRecoveryContext, ConnectionStatusContext, type ShellConnectionStatus } from "../chrome/connection";
import { onAppResume } from "./resume";
import { disposeSessionCollections } from "./sessionCollections";
import { setCaptureTransport } from "../logs/capture";

/** The edge's same-origin API marker, resolved against document.location. */
export function bridgePathFor(baseUrl: string): string {
  const mount = baseUrl.endsWith("/") ? baseUrl : baseUrl + "/";
  return mount + "_memql/ws";
}

export const osBridgePath = bridgePathFor(import.meta.env.VITE_OS_API_BASE || import.meta.env.BASE_URL);

interface OsConnectionValue {
  connection: Connection | null;
}

const Ctx = createContext<OsConnectionValue>({ connection: null });

export function useOsConnection(): Connection | null {
  return useContext(Ctx).connection;
}

async function toAuth(source: OsAuthSource): Promise<ConnectionAuth | undefined> {
  const bearer = await source.bearer();
  if (bearer === null || bearer === "") return undefined;
  return { bearer, onTokenExpired: () => source.refresh() };
}

const REDIAL_DELAY_MS = 5_000;

export function OsConnectionProvider({
  authSource,
  enabled,
  children,
}: {
  authSource: OsAuthSource;
  enabled: boolean;
  children: ReactNode;
}) {
  const [connection, setConnection] = useState<Connection | null>(null);
  const [status, setStatus] = useState<ShellConnectionStatus>("disconnected");
  const generation = useRef(0);
  const retryRef = useRef<() => void>(() => {});

  useEffect(() => {
    if (!enabled) {
      setConnection(null);
      setStatus("disconnected");
      return;
    }
    generation.current += 1;
    const mine = generation.current;
    let conn: Connection | null = null;
    let unsubscribe: (() => void) | null = null;
    let redial: ReturnType<typeof setTimeout> | null = null;
    let disposed = false;
    let opening = false;

    const open = async () => {
      if (disposed || opening) return;
      opening = true;
      if (redial) clearTimeout(redial);
      setStatus("reconnecting");
      try {
        const auth = await toAuth(authSource);
        const dialed = await Connection.dial({
          endpoint: osBridgePath,
          ...(auth ? { auth } : {}),
          clientId: "memql-os",
          sdkName: "memql-os",
          // SDK-owned reconnect (memql#4537): redial, replay every
          // subscription, and report status -- the dock dot renders it.
          reconnect: { enabled: true },
        });
        if (disposed || generation.current !== mine) {
          dialed.close();
          return;
        }
        conn = dialed;
        unsubscribe = dialed.onStatusChange((ev: { status: ConnectionStatus }) => {
          setStatus(ev.status);
        });
        setConnection(dialed);
      } catch {
        if (disposed || generation.current !== mine) return;
        // The INITIAL dial failed (SDK reconnect only exists once a stream
        // did): report honestly and retry on a quiet cadence.
        setStatus("disconnected");
        redial = setTimeout(() => void open(), REDIAL_DELAY_MS);
      } finally { opening = false; }
    };

    const retry = () => {
      if (disposed) return;
      if (conn) conn.retryNow();
      else void open();
    };
    retryRef.current = retry;
    const stopResume = onAppResume(retry);

    void open();
    return () => {
      disposed = true;
      stopResume();
      retryRef.current = () => {};
      if (redial) clearTimeout(redial);
      unsubscribe?.();
      if (conn) disposeSessionCollections(conn);
      conn?.close();
      setConnection(null);
    };
  }, [enabled, authSource]);

  // The log capture's send (epic memql#4895): `logsRecordClient` over THIS
  // connection while there is one, and nothing while there is not -- the
  // capture holds its queue up to the cap and sends when a connection comes
  // back. An unawaited call whose rejection the capture swallows, so a
  // failing send can never re-enter the capture that made it.
  useEffect(() => {
    if (connection === null) {
      setCaptureTransport(null);
      return undefined;
    }
    setCaptureTransport((session, lines) => connection.query.logsRecordClient({ session, lines }));
    return () => setCaptureTransport(null);
  }, [connection]);

  const value = useMemo(() => ({ connection }), [connection]);
  const recovery = useMemo(() => ({ managed: enabled, retry: () => retryRef.current() }), [enabled]);
  return (
    <Ctx.Provider value={value}>
      <ConnectionRecoveryContext.Provider value={recovery}>
        <ConnectionStatusContext.Provider value={status}>{children}</ConnectionStatusContext.Provider>
      </ConnectionRecoveryContext.Provider>
    </Ctx.Provider>
  );
}
