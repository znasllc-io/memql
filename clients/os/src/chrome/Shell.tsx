import { isRoleTestTab } from "../auth/roleTest";
import { InMemoryResumeStore } from "../items/uploadResume";
import { RoleTestBanner } from "../auth/RoleTestBanner";
import { LegalNoticeBanner } from "../auth/LegalNoticeBanner";
import { StorageHealthProvider, StorageWarning } from "../cluster/storage/StorageHealth";
import { AskNavigator } from "../ask/AskNavigator";
import { SharedExternalConnectionsProvider } from "../modules/connections/useExternalConnections";
import { SharedCredentialsProvider } from "../modules/connections/useSourceCredentials";
import { SharedSourceConnectionsProvider } from "../modules/connections/connections";
import { IdentityOpenDispatcher } from "../apps/identity/IdentityOpenDispatcher";
import { SharedPackagesProvider } from "../apps/deployables/packages/usePackages";
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";

import type { ChromeLayout } from "../app/layout";
import { useAskReadiness } from "../ask/useAskReadiness";
import { AskProvider } from "../ask/AskProvider";
import { ThemeStore } from "../themes/ThemeStore";
import { openMicrophone } from "../ask/micCapture";
import { SdkTranscriber } from "../ask/sdkVoice";
import type { VoicePorts } from "../ask/voiceSession";
import { AskSheet } from "../ask/AskSheet";
import { ConnectionNotice } from "../kit/ConnectionNotice";
import { SdkAskTransport } from "../ask/sdkTransport";
import { type AskTransport } from "../ask/askController";
import { OS_REGISTRY } from "../apps/registry";
import { ConceptOpenDispatcher } from "../apps/concepts/ConceptOpenDispatcher";
import { CalendarOpenDispatcher } from "../apps/calendar/CalendarOpenDispatcher";
import { RunOpenDispatcher } from "../apps/deployables/pipelines/RunOpenDispatcher";
import { ConnectReturnDispatcher } from "../apps/deployables/sources/ConnectReturnDispatcher";
import { SetupFactsScope } from "../apps/setup/SetupFactsScope";
import { SetupPresence } from "../apps/setup/SetupPresence";
import { SetupReturnDispatcher } from "../apps/setup/SetupReturnDispatcher";
import { AuthSourceProvider } from "../auth/context";
import type { OsAuthSource } from "../auth/source";
import type { OsRuntimeConfig } from "../cluster/config";
import { EdgeUploadProvider, libraryArtifactResolver } from "../items/edgeUpload";
import { type UploadProvider } from "../items/upload";
import { SdkDesktopGateway } from "../live/desktopGateway";
import { MachinesProvider } from "../live/machines";
import { OsConnectionProvider, useOsConnection } from "../live/connection";
import { installCapture } from "../logs/capture";
import type { ProfileAccess } from "../modules/profile/access";
import { useResolvedAccess } from "../modules/profile/useResolvedAccess";
import { useMyAccounts } from "./accounts/useMyAccounts";
import { watchAccountSession } from "./accounts/switchAccount";
import { useRoleLadder } from "../modules/profile/useRoleLadder";
import { useEffectiveAccess } from "../modules/profile/useEffectiveAccess";
import { DEFAULT_PLACEMENT, type PlacementTokens } from "../system/placement";
import { activeDesk } from "../system/desks";
import { GraphDesktopStore } from "../system/graphStore";
import { DESKTOP_STORE_KEY, LocalDesktopStore, type DesktopStore } from "../system/store";
import { accountStorageKey, accountStorageScopeFor, accountStorageScopeKey, setAccountStorageScope } from "../system/accountStorage";
import { desktopScale, setOsScale } from "../system/scale";
import { SessionProvider, useSession } from "./access";
import { CaptureContextInstaller } from "./CaptureContext";
import { CoreGate } from "./CoreGate";
import { DesktopAccessScope, useHasNoModelAccess } from "./desktopAccessContext";
import { Desktop } from "./Desktop";
import { suppressBrowserMenu } from "./browserMenu";
import { Dock } from "./Dock";
import { ShellDragScope } from "./dragScope";
import { gridForViewport, OsProvider, useOs } from "./state";
import { LauncherOverlay } from "./LauncherOverlay";
import { PhoneShell } from "./PhoneShell";
import { useReadinessFeed } from "../live/readiness";

// The shell (spec A): providers + the layout split. Desktop and iPad get
// the desk world; the phone gets its own chrome. Transports and stores
// are injectable so tests and PR B swap them without touching chrome.

export interface ShellPorts {
  askTransport?: AskTransport;
  /**
   * Ask's voice wiring. Absent = the shell builds the browser one; `null` =
   * this window deliberately has none, and the mic control says so. jsdom has
   * no audio stack, so the suite's harnesses pass null rather than leaving
   * every Ask test one keystroke away from calling getUserMedia.
   */
  askVoice?: VoicePorts | null;
  uploads?: UploadProvider;
  store?: DesktopStore;
  /** Tests: skip dialing the cluster entirely. */
  disableConnection?: boolean;
}

export function Shell({
  layout,
  onSignOut,
  access = null,
  config,
  authSource,
  ports = {},
}: {
  layout: ChromeLayout;
  onSignOut: () => void;
  access?: ProfileAccess | null;
  config: OsRuntimeConfig;
  /** The credential seam; absent = dial and fetch with nothing. */
  authSource?: OsAuthSource;
  ports?: ShellPorts;
}) {
  const source = useMemo<OsAuthSource>(
    () => authSource ?? { bearer: async () => null, refresh: async () => null },
    [authSource],
  );

  const [screen, setScreen] = useState(() => ({ w: window.innerWidth, h: window.innerHeight }));
  useEffect(() => {
    const onResize = () => setScreen({ w: window.innerWidth, h: window.innerHeight });
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);
  // THE WHOLE DESKTOP SCALES WITH THE SCREEN (system/scale.ts): the page is
  // zoomed by `scale` and the desk lays out in screen / scale CSS pixels, so
  // placement, the icon grid and the dock all grow together. The phone has no
  // desk and is never 1440 wide; it stays at x1. The role-test banner is 64
  // CSS pixels, zoomed like everything else.
  const scale = layout === "phone" ? 1 : desktopScale(screen.w);
  const viewport = useMemo(
    () => ({ w: screen.w / scale, h: screen.h / scale - (isRoleTestTab() ? 64 : 0) }),
    [screen, scale],
  );
  useLayoutEffect(() => {
    setOsScale(scale);
    return () => setOsScale(1);
  }, [scale]);

  const grid = useMemo(() => gridForViewport(viewport.w, viewport.h), [viewport]);

  // The front end's own log capture (epic memql#4895): window errors,
  // unhandled rejections, console.error and console.warn, batched to the
  // cluster through the connection below. Installed ONCE per page -- the
  // installer is idempotent -- and here rather than in main.tsx because the
  // two seams it needs, the connection and the focused window, are both this
  // shell's.
  useEffect(() => {
    installCapture();
  }, []);

  // ===========================================================================
  // SESSION RESOLVES *INSIDE* THE CONNECTION, AND THAT ORDER IS THE FIX
  // ===========================================================================
  // Who is signed in comes from `query.getMyAccess()` on the shell's own
  // stream, so the provider that supplies it has to sit BELOW the one that
  // dials. It used to sit above, which is why the facts were fetched over HTTP
  // instead -- from a route that does not exist, silently yielding "no role"
  // to everyone forever (see `useResolvedAccess`).
  //
  // `access` stays a prop and still WINS when given: every test harness and
  // preview passes one, and a caller that already knows is not asking.
  return (
    <AuthSourceProvider source={source}>
      {/* The credential seam, reachable from inside an app. An app that
          uploads somewhere the shell's own provider does not point at builds
          its own provider from this, and gets `bearer()` rather than the
          token. */}
      <OsConnectionProvider authSource={source} enabled={!ports.disableConnection}>
        <SessionScope access={access} config={config} signOut={onSignOut}>
          <RoleTestBanner />
        {/* WHAT THIS CLUSTER STILL NEEDS SET UP, read once for the three
            surfaces that ask (epic memql#5118). Above the desk, because the
            gate below renders instead of it and the presence effect inside it
            has to run when the setup widget is absent. */}
        <StorageHealthProvider>
        <SetupFactsScope>
        <MachinesProvider>
        {/* THE PERSON'S OWN MODEL ACCESS, read once and above Ask (design
            record 2026-11-25-who-gets-into-memql-os). It decides whether they
            get Ask: the Ask provider inside ShellTransports, the roster's Ask
            widget and the gate's first draw all read this one answer. */}
        <DesktopAccessScope>
          <ShellTransports source={source} ports={ports}>
            {(uploads, desktopStore) => (
              <ShellRoster grid={grid} store={desktopStore} layout={layout}>
                {/* THE CORE GATE, INSIDE the roster and around the layout (D1).
                    It renders in place of the desk while the cluster's `ai`
                    verdict is `unconfigured`: the setup screen for the
                    cluster's owners and developers, and for everybody else the
                    page saying it is not set up yet. Either way nothing behind
                    it -- no app, no dock, no launcher -- is mounted at all. On
                    any other verdict everybody enters; a person's own model
                    access decides only whether they get Ask.

                    INSIDE rather than around `ShellRoster`, and the difference
                    is not cosmetic. The gate's stops offer their acts through
                    `useAppReach`, which reads `useOsIfPresent()`: outside the
                    roster that answers null, every section list is empty, and
                    the inference stop degrades to "Pair a machine in Fleet,
                    under Machines" -- prose pointing at an app the gate has
                    not mounted. An owner on a local cluster would then have
                    Sign out as the only working control on a screen demanding
                    they set up inference.

                    The roster's own siblings -- the return dispatchers, the
                    capture installer and SetupPresence -- stay OUTSIDE the
                    gate, because they must keep running while it draws. */}
                <CoreGate onSignOut={onSignOut} waitForReadiness={!ports.disableConnection}>
                {layout === "phone" ? (
                  <div
      className="os-root"
      data-os-root
      data-role-test={isRoleTestTab() || undefined}
      data-layout={layout}
      onContextMenu={suppressBrowserMenu}
    >
                    <PhoneShell onSignOut={onSignOut} />
                    <AskNavigator />
                  </div>
                ) : (
                  <DesktopChrome
                    layout={layout}
                    viewport={viewport}
                    uploads={uploads}
                    onSignOut={onSignOut}
                  />
                )}
                </CoreGate>
              </ShellRoster>
            )}
          </ShellTransports>
        </DesktopAccessScope>
        </MachinesProvider>
        </SetupFactsScope>
        </StorageHealthProvider>
        </SessionScope>
      </OsConnectionProvider>
    </AuthSourceProvider>
  );
}

/**
 * Resolves the session against the live connection and provides it.
 *
 * A component rather than a hook call in `Shell`, because the read needs the
 * Connection and `Shell` renders the provider that creates it -- a hook there
 * would run one level too high and always see null.
 */
function SessionScope({
  access,
  config,
  signOut,
  children,
}: {
  access: ProfileAccess | null;
  config: OsRuntimeConfig;
  signOut: () => void;
  children: ReactNode;
}) {
  const resolved = useResolvedAccess(access);
  // The role LADDER, read here for the same reason the identity is: both need
  // the Connection, and both are facts about the cluster this session is
  // talking to (epic memql#4832, D1). It installs a module-level ordering
  // rather than joining `value`, because roleAdmits keeps its signature --
  // threading a ladder through every one of its ~20 call sites would be a
  // second spelling of "can this actor see this", which this shell has
  // exactly one of on purpose.
  //
  // `ladderLoaded` rides on the session facts so a surface can tell "you may
  // not reach this" from "the shell does not know yet" -- two states that
  // both hide an app and must not read the same to the person in front of it.
  const ladderLoaded = useRoleLadder();
  // THE EFFECTIVE CAPABILITY SET (epic memql#5289, D10): what this person may
  // open, read once per sign-in and again on focus and after a grant write.
  // It installs module state beside the ladder for the ladder's reason --
  // `holds` keeps one signature at every call site -- and the EPOCH rides on
  // the session facts so the roster recomputes the moment the set lands.
  const accessEpoch = useEffectiveAccess();
  // Readiness is retained HERE and nowhere else, so every window, mark and
  // Set up group reads one answer. See src/live/readiness.tsx.
  const readiness = useReadinessFeed();
  const accounts = useMyAccounts(resolved);
  const sessionId = resolved?.sessionId ?? "";
  const connection = useOsConnection();
  useEffect(() => watchAccountSession(connection, sessionId), [connection, sessionId]);
  useLayoutEffect(() => {
    setAccountStorageScope(resolved);
    return () => setAccountStorageScope(null);
  }, [resolved]);
  const value = useMemo(
    () => ({ access: resolved, config, signOut, ladderLoaded, accessEpoch, readiness, accounts }),
    [resolved, config, signOut, ladderLoaded, accessEpoch, readiness, accounts],
  );
  return <SessionProvider value={value}>{children}</SessionProvider>;
}

/**
 * The app roster, gated by the RESOLVED role.
 *
 * Split out for the same reason `SessionScope` is: `actorRole` used to be read
 * off `Shell`'s prop, which is exactly the value that was always null in
 * production. Reading it from context here means the launcher, the dock and
 * open-by-id all see the role the cluster actually reported.
 */
function ShellRoster({
  grid,
  store,
  layout,
  children,
}: {
  grid: ReturnType<typeof gridForViewport>;
  store: DesktopStore;
  layout: ChromeLayout;
  children: ReactNode;
}) {
  const { access, accounts, ladderLoaded, accessEpoch } = useSession();
  // NO MODEL ACCESS, NO ASK (design record 2026-11-25-who-gets-into-memql-os).
  // The dock's and the phone bar's Ask, the sheet and every "Ask about this"
  // follow the Ask provider's `canAsk`. The Ask WIDGET is a registry entry and
  // not a child of that provider, so it leaves this person's registry here:
  // the desk draws none (a widget id the registry does not have is drawn as
  // nothing), and neither the desk menu nor the launcher offers one. An item
  // already on their desk stays in the document and is drawn again the moment
  // they have access. `holds()` is deliberately not touched: it is the
  // engine's answer about grants and nothing derived.
  const noAsk = useHasNoModelAccess();
  const manyAccounts = (accounts?.value?.accounts.length ?? 0) >= 2;
  const registry = useMemo(() => ({
    ...OS_REGISTRY,
    widgets: noAsk ? OS_REGISTRY.widgets.filter((w) => w.requires !== "app:ask") : OS_REGISTRY.widgets,
    // Accounts is session-dependent, not a capability: an old engine, a person
    // in one account, and the first pending read do not offer the section.
    apps: OS_REGISTRY.apps.map((app) => app.id === "profile" && !manyAccounts
      ? { ...app, sections: app.sections?.filter((section) => section.id !== "accounts") }
      : app),
  }), [noAsk, manyAccounts]);
  return (
    <OsProvider
      // A resolved person/account gets a fresh provider over its own cache;
      // the provisional pre-MyAccess document is never saved into that cache.
      key={accountStorageScopeKey(access)}
      registry={registry}
      actorRole={access?.role ?? ""}
      // The effective set's epoch (epic memql#5289): the roster gates on the
      // capability set now, and it lands after the role and changes on
      // focus. Threading it here is what makes every app list recompute.
      accessEpoch={accessEpoch ?? 0}
      // The role LADDER's load state (memql#4857): the roster gates on the
      // role, and roleAdmits cannot answer until the ladder lands. Threading
      // it through here is what makes the launcher and dock recompute the
      // moment it does, rather than staying with the empty-ladder answer.
      ladderLoaded={ladderLoaded ?? false}
      grid={grid}
      store={store}
      layout={layout}
    >
      {/* A GitHub connect that has come back lands here: it opens the app
          that asked and hands the answer over as a window intent (epic
          memql#4915). Renders nothing, and does nothing at all on a browser
          that did not arrive from a callback -- which is every other one. It
          sits INSIDE OsProvider because opening an app is a shell act. */}
      <SharedPackagesProvider><SharedCredentialsProvider><SharedSourceConnectionsProvider><SharedExternalConnectionsProvider>
      <ConnectReturnDispatcher />
      <SetupReturnDispatcher />
      {/* Whether the setup widget is on the active desk at all -- derived from
          the feed and the ladder, never seeded (epic memql#5118, D4). Renders
          nothing. It sits INSIDE OsProvider because putting a card on a desk
          is a shell act, and it must be able to run while the widget's own
          gate is unmounted, which is exactly when the widget is absent. */}
      <SetupPresence />
      {/* A concept named in the address opens the Concepts app on it (epic
          memql#5009) -- the VS Code extension's handoff, and the shell's
          answer to a portal route that no longer exists. Renders nothing,
          and does nothing on a browser that arrived without the marker. */}
      <ConceptOpenDispatcher />
      {/* A pipeline run named in the address opens Deployables' Runs on it
          (epic memql#5479): a check run's details link on GitHub. */}
      <RunOpenDispatcher />
      <CalendarOpenDispatcher />
      <IdentityOpenDispatcher />
      {/* Where a captured line comes from: the focused window's app and
          section, read from this provider's state at capture time. */}
      <CaptureContextInstaller />
      {children}
      </SharedExternalConnectionsProvider></SharedSourceConnectionsProvider></SharedCredentialsProvider></SharedPackagesProvider>
    </OsProvider>
  );
}

// The default transports need the live connection, so they compose INSIDE
// the connection provider; injected ports (tests, previews) still win.
function ShellTransports({
  source,
  ports,
  children,
}: {
  source: OsAuthSource;
  ports: ShellPorts;
  children: (uploads: UploadProvider, store: DesktopStore) => ReactNode;
}) {
  const connection = useOsConnection();
  const { access } = useSession();
  const askAvailability = useAskReadiness();
  const askTransport = useMemo<AskTransport>(
    () => ports.askTransport ?? new SdkAskTransport(() => connection?.dispatcher ?? null),
    [ports.askTransport, connection],
  );
  // Voice's two halves: the microphone (pure browser) and the transcription
  // wire (this shell's one connection). Built here for the same reason the
  // chat transport is -- one Ask, three entry points, and exactly one place
  // that knows how to reach the cluster.
  const askVoice = useMemo<VoicePorts | null>(() => {
    if (ports.askVoice !== undefined) return ports.askVoice;
    return {
      openMicrophone: () => openMicrophone(),
      transcriber: new SdkTranscriber(() => connection?.dispatcher ?? null),
    };
  }, [ports.askVoice, connection]);
  const liveConnection = useRef(connection);
  liveConnection.current = connection;
  const uploads = useMemo<UploadProvider>(
    () => ports.uploads ?? new EdgeUploadProvider(() => source.bearer(), undefined, undefined, {
      ...(isRoleTestTab() ? { resume: new InMemoryResumeStore() } : {}),
      resolveArtifact: libraryArtifactResolver(() => liveConnection.current),
    }),
    [ports.uploads, source],
  );
  // The desktop store is local until there is a cluster to roam to. Its cache
  // key is resolved BEFORE the account-scoped OsProvider mounts; an old engine
  // keeps the original unkeyed name. A connection swap still creates the graph
  // store, but an SDK reconnect does not restart the resolve-then-write sequence.
  const desktopKey = accountStorageKey(DESKTOP_STORE_KEY, accountStorageScopeFor(access));
  const desktopStore = useMemo<DesktopStore>(() => {
    if (ports.store) return ports.store;
    const fallback = new LocalDesktopStore(isRoleTestTab() ? null : undefined, DESKTOP_STORE_KEY, accountStorageScopeFor(access));
    if (connection === null) return fallback;
    return new GraphDesktopStore(fallback, new SdkDesktopGateway(connection));
  }, [ports.store, connection, desktopKey]);
  return (
    <AskProvider transport={askTransport} voice={askVoice} uploads={uploads} availability={askAvailability}>
      {children(uploads, desktopStore)}
    </AskProvider>
  );
}

function DesktopChrome({
  layout,
  viewport,
  uploads,
  onSignOut,
}: {
  layout: ChromeLayout;
  viewport: { w: number; h: number };
  uploads: UploadProvider;
  onSignOut: () => void;
}) {
  const { actions, state } = useOs();
  const fullscreen = activeDesk(state.shell).windows.some(id => state.shell.windows[id]?.mode === "fullscreen");
  const [launcherOpen, setLauncherOpen] = useState(false);
  // Themes is chrome, like Ask -- see themes/ThemeStore.tsx. Opening it
  // CLOSES the Launcher, because the Launcher is a full-screen glass overlay
  // and the marketplace's whole gesture is watching this desktop restyle.
  const [themesOpen, setThemesOpen] = useState(false);

  const [storageWarningHeight, setStorageWarningHeight] = useState(0);
  // The storage warning sits just above the dock, so windows stop above it too.
  const placement = useMemo<PlacementTokens>(
    () => ({ ...DEFAULT_PLACEMENT, dockReserve: DEFAULT_PLACEMENT.dockReserve + storageWarningHeight }),
    [storageWarningHeight],
  );

  // Desk keyboard bindings (spec A): scoped off editable targets and off
  // window content. The launcher toggle works everywhere.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (!(event.ctrlKey && event.shiftKey)) return;
      if (event.key === " " || event.code === "Space") {
        event.preventDefault();
        setLauncherOpen((v) => !v);
        return;
      }
      const target = event.target instanceof HTMLElement ? event.target : null;
      if (target?.closest("input, textarea, [contenteditable], [data-os-window-content]")) return;
      if (event.key === "ArrowLeft") {
        event.preventDefault();
        actions.switchDeskBy(-1);
      } else if (event.key === "ArrowRight") {
        event.preventDefault();
        actions.switchDeskBy(1);
      } else if (/^[1-9]$/.test(event.key)) {
        const desk = state.shell.desks[Number(event.key) - 1];
        if (desk) {
          event.preventDefault();
          actions.switchDesk(desk.id);
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [actions, state.shell.desks]);

  return (
    <div
      className="os-root"
      data-os-root
      data-role-test={isRoleTestTab() || undefined}
      data-layout={layout}
      onContextMenu={suppressBrowserMenu}
    >
      {/* ONE DRAG CONTEXT OVER BOTH (epic memql#4784). The desktop and the
          dock are siblings, and each used to own a DndContext of its own --
          which meant a drag begun on a desk icon or in a Files window could
          never resolve a drop in the dock at all. The Bin is the first target
          on the far side of that line. */}
      <ShellDragScope>
        <Desktop viewport={viewport} placement={placement} uploads={uploads} hidePager={fullscreen} />
        <Dock hidden={fullscreen} onOpenLauncher={() => setLauncherOpen(true)} onSignOut={onSignOut} />
      </ShellDragScope>
      <ConnectionNotice className="os-connection-floating" />
      <LauncherOverlay
        open={launcherOpen}
        onClose={() => setLauncherOpen(false)}
        onOpenThemes={() => {
          setLauncherOpen(false);
          setThemesOpen(true);
        }}
      />
      <StorageWarning onHeightChange={setStorageWarningHeight} />
      {/* What this sign-in accepted, when a legal document's version changed
          under the person (the documents promise notice in the platform).
          Reads one identity page after sign-in, says so once, dismissible. */}
      <LegalNoticeBanner />
      <ThemeStore open={themesOpen} onClose={() => setThemesOpen(false)} />
      <AskNavigator />
      <AskSheet dockReserve={placement.dockReserve} />
    </div>
  );
}
