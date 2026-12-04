import { useEffect, useRef, useState } from "react";
import { ErrorNotice } from "../ErrorDetails";
import { problem, type MeliMessage } from "../problems";

export interface PreparedAssertion {
  id: string;
  publicKey: Record<string, unknown>;
  expiresAt: number;
}
export interface PlanAssertion {
  challengeId: string;
  credential: object;
}

export function PlanPasskeyButton({
  origin,
  prepare,
  onAssertion,
  onPrompting,
}: {
  origin: string;
  prepare: (signal: AbortSignal) => Promise<PreparedAssertion>;
  onAssertion: (value: PlanAssertion) => void;
  onPrompting: (value: boolean) => void;
}) {
  const frame = useRef<HTMLIFrameElement>(null);
  const [attempt, setAttempt] = useState(0);
  const [request, setRequest] = useState<PreparedAssertion>();
  const [error, setError] = useState<MeliMessage>("");
  const [ready, setReady] = useState(false);
  const used = useRef(false);
  useEffect(() => {
    const life = new AbortController();
    used.current = false;
    setError("");
    setReady(false);
    setRequest(undefined);
    void prepare(life.signal)
      .then((value) => {
        if (!life.signal.aborted) setRequest(value);
      })
      .catch((cause) => {
        if (!life.signal.aborted)
          setError(problem(cause, "Meli couldn’t prepare your passkey check."));
      });
    return () => life.abort();
  }, [prepare, attempt]);
  useEffect(() => {
    if (!request) return;
    const expire = window.setTimeout(
      () => {
        setError(
          "This passkey check expired. Prepare a new check to approve this plan.",
        );
        onPrompting(false);
      },
      Math.max(0, request.expiresAt - Date.now()),
    );
    return () => clearTimeout(expire);
  }, [request, onPrompting]);
  useEffect(() => {
    if (!request || ready || error) return;
    const timeout = window.setTimeout(
      () =>
        setError(
          "The identity service couldn’t open the passkey button here. Reload the check to try again.",
        ),
      12000,
    );
    return () => clearTimeout(timeout);
  }, [request, ready, error]);
  useEffect(() => {
    if (!request || error) return;
    const receive = (event: MessageEvent) => {
      if (
        !frame.current?.contentWindow ||
        event.source !== frame.current.contentWindow ||
        event.origin !== origin ||
        event.data?.type !== "meli:plan-passkey" ||
        used.current
      )
        return;
      switch (event.data.phase) {
        case "ready":
          setReady(true);
          break;
        case "started":
          onPrompting(true);
          break;
        case "credential":
          if (
            !event.data.credential ||
            typeof event.data.credential !== "object"
          )
            return;
          used.current = true;
          onPrompting(false);
          onAssertion({
            challengeId: request.id,
            credential: event.data.credential,
          });
          break;
        case "cancelled":
          onPrompting(false);
          setError("No passkey was used. You can try again.");
          break;
        case "unavailable":
          onPrompting(false);
          setError(
            "This browser couldn’t verify your passkey in Meli. Use a current browser that supports embedded passkey approval.",
          );
          break;
      }
    };
    window.addEventListener("message", receive);
    return () => window.removeEventListener("message", receive);
  }, [request, error, origin, onAssertion, onPrompting]);
  if (error)
    return (
      <div>
        <ErrorNotice value={error} />
        <button type="button" onClick={() => setAttempt((n) => n + 1)}>
          Retry passkey check
        </button>
      </div>
    );
  if (!request)
    return (
      <button type="button" disabled>
        Preparing passkey…
      </button>
    );
  return (
    <iframe
      ref={frame}
      src={new URL("/passkey/goal-plan", origin).href}
      width="179"
      height="46"
      style={{ border: 0, maxWidth: "100%" }}
      aria-label="Approve with passkey"
      allow={`publickey-credentials-get ${origin}`}
      referrerPolicy="no-referrer"
      onLoad={() =>
        frame.current?.contentWindow?.postMessage(
          { type: "meli:prepare-passkey", publicKey: request.publicKey },
          origin,
        )
      }
    />
  );
}
