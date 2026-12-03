import { useEffect, useRef, useState } from "react";
import { canCoordinateIdentityRefresh } from "../auth/identityClient";
import { IdentityFrame } from "../auth/IdentityFrame";
import { EntryPending, useEntryTransition } from "../kit/EntryPending";
import { Button } from "../kit/controls";

export function SignIn({
  status,
  onSignIn,
  sandbox = false,
}: {
  status: "signed-out" | "unavailable";
  onSignIn: () => Promise<void>;
  sandbox?: boolean;
}) {
  const supportedBrowser = canCoordinateIdentityRefresh();
  const started = useRef(false);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    if (sandbox || status !== "signed-out" || !supportedBrowser || started.current) return;
    started.current = true;
    void onSignIn().catch(() => setFailed(true));
  }, [sandbox, status, supportedBrowser, onSignIn]);

  const entryTransition = useEntryTransition(!sandbox && supportedBrowser && status === "signed-out" && !failed);
  if (sandbox && status === "signed-out" && supportedBrowser && !failed) return (
    <IdentityFrame title="Sandbox access denied" lead="Sign in as an owner or developer of this deployable’s account.">
      <Button tone="primary" onClick={() => void onSignIn().catch(() => setFailed(true))}>Sign in</Button>
    </IdentityFrame>
  );
  if (entryTransition.show) return <EntryPending label="Opening sign-in" leaving={entryTransition.leaving} />;

  return (
    <IdentityFrame title="Sign-in is unavailable">
        <p role="alert">
          {!supportedBrowser
            ? "Update your browser to keep sign-in in sync across tabs. MemQL OS requires Web Locks support."
            : failed
            ? "We couldn’t open sign-in. Allow this site to store sign-in data in your browser, then try again."
            : "Identity or ownership status is unavailable. Reconnect and try again."}
        </p>
        {supportedBrowser && <Button tone="primary" onClick={() => window.location.reload()}>Retry</Button>}
    </IdentityFrame>
  );
}
