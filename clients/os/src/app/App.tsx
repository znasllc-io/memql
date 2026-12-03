import { SandboxEntry } from "../auth/SandboxEntry";
import type { SandboxRequest } from "../auth/sandboxRequest";
import { OsConnectionProvider } from "../live/connection";
import { EntryPending, useEntryTransition } from "../kit/EntryPending";
import { BootCurtain, bootFinished, bootReached } from "../kit/BootCurtain";
import { useEffect, useState } from "react";

import { AuthProvider, useAuth } from "../auth/AuthProvider";
import { SignIn } from "../chrome/SignIn";
import { Shell } from "../chrome/Shell";
import { layoutFromWindow, type ChromeLayout } from "./layout";
import { IdentityScreen } from "../auth/IdentityScreen";

export function App({ sandboxRequest = null }: { sandboxRequest?: SandboxRequest | null } = {}) {
  return (
    <>
      <AuthProvider>
        <OsBoot sandboxRequest={sandboxRequest} />
      </AuthProvider>
      <BootCurtain />
    </>
  );
}

/** Rendered beside a destination that is not the desktop: the first load ends here. */
function BootDone() {
  useEffect(() => bootFinished(), []);
  return null;
}

function OsBoot({ sandboxRequest }: { sandboxRequest: SandboxRequest | null }) {
  const { status, signIn, signOut, config, authSource, entry } = useAuth();
  const [layout, setLayout] = useState<ChromeLayout>(() => layoutFromWindow(window));
  const entryTransition = useEntryTransition(status === "loading");
  useEffect(() => { if (status !== "loading") bootReached(1); }, [status]);

  useEffect(() => {
    const update = () => setLayout(layoutFromWindow(window));
    const queries = ["(hover: hover)", "(pointer: fine)", "(pointer: coarse)"];
    const mqls = queries.map((q) => window.matchMedia(q));
    for (const mq of mqls) mq.addEventListener("change", update);
    return () => {
      for (const mq of mqls) mq.removeEventListener("change", update);
    };
  }, []);

  // NO ACCESS FETCH HERE ANY MORE (memql#4775). Boot used to read the session
  // over HTTP from `{identityUrl}/me/api/profile` -- a route nothing serves --
  // and hand the null result down as a prop, which is how every role-gated app
  // came to be invisible to everybody. The Shell now resolves it from the
  // cluster stream it already dials; see `modules/profile/useResolvedAccess`.
  //
  // Nothing replaces it at THIS level on purpose: the read needs the
  // Connection, and the Connection is created inside the Shell.

  if (entryTransition.show) {
    return <EntryPending leaving={entryTransition.leaving} />;
  }
  if (status !== "unavailable" && entry && !(status === "signed-in" && entry.startsWith("/me"))) return <><BootDone /><IdentityScreen initialPath={entry} /></>;
  if (status === "unclaimed") return <><BootDone /><IdentityScreen initialPath="/setup" /></>;
  if (status === "signed-out" || status === "unavailable") {
    return <><BootDone /><SignIn status={status} onSignIn={signIn} sandbox={Boolean(sandboxRequest)} /></>;
  }
  if (sandboxRequest) return <>
    <BootDone />
    <OsConnectionProvider authSource={authSource} enabled>
      <SandboxEntry request={sandboxRequest} />
    </OsConnectionProvider>
  </>;
  return <Shell layout={layout} onSignOut={signOut} config={config} authSource={authSource} />;
}
