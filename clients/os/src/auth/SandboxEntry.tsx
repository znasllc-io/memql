import { useEffect, useRef, useState } from "react";
import type { Connection } from "@znasllc-io/memql-sdk-core/client";
import { useOsConnection } from "../live/connection";
import { useConnectionRecovery } from "../chrome/connection";
import { Button } from "../kit/controls";
import { IdentityFrame } from "./IdentityFrame";
import {
  finishSandboxRequest,
  sandboxReturnUrl,
  type SandboxRequest,
} from "./sandboxRequest";

export function SandboxEntry({ request }: { request: SandboxRequest }) {
  const connection = useOsConnection();
  const { retry } = useConnectionRecovery();
  const pending = useRef<{
    request: SandboxRequest;
    connection: Connection;
    answer: Promise<string>;
  } | null>(null);
  const [failure, setFailure] = useState<"denied" | "unavailable" | null>(null);
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (!connection) {
      const timer = window.setTimeout(() => setFailure("unavailable"), 12_000);
      return () => window.clearTimeout(timer);
    }
    let active = true;
    if (
      pending.current?.connection !== connection ||
      pending.current.request !== request
    ) {
      const answer = connection.query
        .siteSandboxAuthorizeBrowser(request, {
          signal: AbortSignal.timeout(20_000),
        })
        .then((result) => sandboxReturnUrl(request, result.single()?.url));
      pending.current = { request, connection, answer };
    }
    pending.current.answer.then(
      (url) => {
        if (active) {
          finishSandboxRequest(window, request);
          window.location.replace(url);
        }
      },
      (err) => {
        if (!active) return;
        const denied = String(err).includes("not authorized");
        if (denied) finishSandboxRequest(window, request);
        setFailure(denied ? "denied" : "unavailable");
      },
    );
    return () => {
      active = false;
    };
  }, [connection, request, attempt]);
  if (failure === "denied")
    return (
      <IdentityFrame
        title="Sandbox access denied"
        lead="Only owners and developers of this deployable’s account can open its sandbox."
      >
        <a href="/">Return to MemQL OS</a>
      </IdentityFrame>
    );
  if (failure === "unavailable")
    return (
      <IdentityFrame title="The sandbox could not be opened">
        <Button
          onClick={() => {
            pending.current = null;
            retry();
            setFailure(null);
            setAttempt((v) => v + 1);
          }}
        >
          Try again
        </Button>
      </IdentityFrame>
    );
  return (
    <IdentityFrame title="Opening sandbox">
      <p role="status">Checking access to {request.hostname}…</p>
    </IdentityFrame>
  );
}
