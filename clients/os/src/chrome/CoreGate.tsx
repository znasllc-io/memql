import { useEffect, useState, type ReactNode } from "react";

import { Button, Notice, Rail, type Stop } from "../kit";
import { EntryLayout } from "../kit/EntryLayout";
import { EntryPending, useEntryTransition } from "../kit/EntryPending";
import { bootFinished, bootReached } from "../kit/BootCurtain";
import { canConfigure, useAppReach } from "../kit/ReadinessStates";
import { API_KEYS_ADD_PART } from "../apps/settings/apikeys/ApiKeysSection";
import { holds } from "../system/roles";
import { useSetupFacts } from "../apps/setup/context";
import { InferenceStop } from "../apps/setup/InferenceStop";
import { ModuleStop } from "../apps/setup/ModuleStop";
import { PasskeyStop } from "../apps/setup/PasskeyStop";
import { PASSKEY_STOP, drawnState, type SetupStop } from "../apps/setup/stops";
import type { ModuleId } from "../system/modules";
import { useSession } from "./access";
import { useKeyLetsIn } from "./keyLetsIn";
import { useOs } from "./state";
import { Mark } from "./Mark";
import { useDesktopAccessAnswer } from "./desktopAccessContext";
import { useOsConnection } from "../live/connection";
import { ChooseAccount } from "./accounts/ChooseAccount";
import { completeAccountSwitch, switchAccount } from "./accounts/switchAccount";

// THE CORE GATE (design record 2026-09-07-core-gate-and-honest-install, D1,
// D2 and D6; design record 2026-11-25-who-gets-into-memql-os).
//
// ===========================================================================
// ONE QUESTION: IS THE CLUSTER SET UP
// ===========================================================================
// The cluster's `ai` readiness verdict alone decides who enters (the owner's
// rule, 2026-11-25). While it is `unconfigured`, only the cluster's owners and
// developers get in, on the setup screen below, because they are the ones who
// set it up; everybody else gets the page that says so (ToldVariant). On any
// other verdict everybody enters.
//
// A PERSON'S OWN MODEL ACCESS DOES NOT COME INTO IT. Somebody with nothing set
// up enters a cluster that is set up like anybody else, and has no Ask
// (`useHasNoModelAccess`; AskProvider and Shell.tsx's roster). Release 0.31.41
// held such a person on a page of their own in place of the desk, whatever the
// cluster's verdict, and let anybody with access of their own into a cluster
// that was not set up. Both are gone. On a cluster that is not set up, a key
// of one's own lets in an owner or developer and nobody else.
//
// ===========================================================================
// AN OS SURFACE, NOT AN ENGINE REFUSAL
// ===========================================================================
// The engine's per-call refusals are already the enforcement. Refusing the
// stream instead would block the very reads the wizard needs, and would take
// from everybody else the feed that tells them to go and ask an owner. The
// readiness rows are readable by every signed-in person and writable only by
// the engine, which is exactly what lets a client-side gate be honest for
// every role.
//
// ===========================================================================
// IT KEYS ON INFERENCE ALONE (D2)
// ===========================================================================
// Storage is always configured on a local cluster and mail is log-only there
// by design (memql#4477), and neither is needed to use the OS. The other core
// stops render in the same rail, unlit and non-blocking, and stay with the
// setup widget after the gate lifts. The lead sentence says so out loud,
// because a rail of four stops with only one of them holding the door is
// otherwise a screen that looks like it wants all four.
//
// ===========================================================================
// INITIAL ENTRY WAITS FOR ITS DESTINATION
// ===========================================================================
// Briefly hold the shared entry frame while readiness, access and setup facts
// arrive, and, for anybody not already known to be an owner or developer,
// until the first check of their own model access settles. That check no
// longer decides entry. It is waited for so the desk is first drawn knowing
// whether Ask belongs on it: without the wait, a person with no model access
// would see Ask in the dock and watch it go. The wait is bounded: three
// seconds from the gate's mount (`waitExpired`). A check that fails settles
// too, and ends the wait at once. Once entered, refreshes never replace the
// page with a loading frame. A missing feed still opens the desktop after the
// bound: an outage is not evidence that the cluster needs configuration.
//
// Nothing is dismissed and nothing is remembered in a browser: the verdict IS
// the state, so there is no Skip and nothing to remember. It lifts on a feed
// change with no reload, and a door that is configured but not live -- a
// laptop asleep -- lifts it: configuration opens the OS, presence decides a
// call.
//
// ===========================================================================
// AN API KEY THAT CAN PAY LETS ITS HOLDER IN (owner decision 2026-11-23)
// ===========================================================================
// Model access is bring-your-own, and a person's API key is a way to a model
// that the cluster's readiness does not count: the feed is the cluster's, the
// same for everybody, and a key is one person's. So the verdict alone does not
// hold an owner or developer whose own key, or one lent to them, can pay: that
// is asked of `inferenceStatus` for them (useKeyLetsIn) whenever this would
// show. It lets nobody else in (owner's rule 2026-11-25: on a cluster that is
// not set up, "nadie debe tener acceso except primary owners y developers").
// The cluster's verdict is unchanged. The screen also offers adding one:
// Settings > API keys, opened straight into its add wizard. Somebody withheld
// from adding keys (the `app:settings/apikeys` part) is offered nothing they
// cannot finish.
//
// Regression tests: test/chrome/coreGate.test.tsx (which of the three is on
// screen, for each role and verdict), test/system/readinessReactivity.test.tsx
// (the same through the real shell).
export function CoreGate({ onSignOut, children, waitForReadiness = true }: {
  onSignOut: () => void; children: ReactNode; waitForReadiness?: boolean;
}) {
  const { access, config, accounts: accountRead, ladderLoaded, readiness } = useSession();
  const connection = useOsConnection();
  const accountValue = accountRead?.value ?? null;
  const defaultAccountEntry = access?.sessionAccountSetBy === "default";
  const doorAccountId = config.account?.id ?? "";
  // The person's own model access, read once above Ask (DesktopAccessScope).
  // Here it is only waited for; it decides Ask, never entry.
  const desktopAccess = useDesktopAccessAnswer();
  const { state } = useOs();
  const facts = useSetupFacts();
  const role = access?.role ?? "";
  // The cluster's owners and developers: the only people a cluster that is not
  // set up lets in, and the setup screen is theirs.
  const exempt = canConfigure(role);
  const [override, setOverride] = useState<string | null>(null);

  const [entered, setEntered] = useState(false);
  const [waitExpired, setWaitExpired] = useState(false);
  const unconfigured = readiness?.of("ai")?.state === "unconfigured";
  const windowsOpen = Object.keys(state.shell.windows).length > 0;
  // Asked with the verdict while it is not yet known who is looking, as it was
  // before the question became an owner's or developer's alone, so an owner's
  // way in does not wait on the identity read and then on this one. Once the
  // identity names somebody else, it is no longer asked and nothing waits on it.
  const keyAnswer = useKeyLetsIn(unconfigured && (exempt || access === null), windowsOpen);
  const settings = useAppReach("settings");
  // Adding a key is offered only where it can be finished: the part, and a
  // Settings window with its API keys section to open.
  const addKey = holds("execute", API_KEYS_ADD_PART) && settings.canOpenWindows && settings.sections.includes("apikeys")
    ? () => settings.open("apikeys", { addKey: true })
    : undefined;
  // The access check is waited for unless the person is already known to be
  // an owner or developer, who keep Ask whatever it answers.
  // Nor on a cluster that is not set up, where nobody it is asked for enters.
  const resolving = (defaultAccountEntry && accountRead?.status === "reading") || (readiness != null && (!readiness.loaded || (!unconfigured && !exempt && desktopAccess?.settled === false) ||
    (unconfigured && (ladderLoaded !== true || access === null || (exempt && (keyAnswer === "unknown" || facts?.known !== true))))));
  const waiting = waitForReadiness && !entered && !waitExpired && resolving && Object.keys(state.shell.windows).length === 0;
  useEffect(() => {
    if (!waiting) { setEntered(true); return; }
    const timer = setTimeout(() => setWaitExpired(true), 3000);
    return () => clearTimeout(timer);
  }, [waiting]);
  const entryTransition = useEntryTransition(waiting || (unconfigured && Object.keys(state.shell.windows).length === 0 && (ladderLoaded !== true || access === null)));
  // The first load's curtain: the cluster's first facts are in, then the destination is drawn.
  useEffect(() => { if (!waiting) bootReached(2); }, [waiting]);
  useEffect(() => { if (!entryTransition.show) bootFinished(); }, [entryTransition.show]);
  if (entryTransition.show) return <EntryPending leaving={entryTransition.leaving} />;

  // Account choice is after authentication and before any desktop content. Only
  // a DEFAULT session is asked: chosen and door sessions enter directly, and an
  // old engine without the session fields never reaches this surface.
  if (defaultAccountEntry && accountRead?.status === "reading") return <EntryPending label="Finding your accounts" />;
  if (defaultAccountEntry && accountRead?.status === "failed") {
    return <EntryLayout><main className="os-core-gate" data-os-account-read="failed"><div className="os-core-gate-column">
      <span className="os-core-gate-mark" aria-hidden><Mark className="os-ask-mark" /></span>
      <Notice tone="error" sentence="Your accounts could not be read." next="No account has been switched." detail={accountRead.error}>
        <div className="os-panel-actions"><Button onClick={() => accountRead.reload()}>Try again</Button></div>
      </Notice>
      <div className="os-core-gate-out"><Button onClick={onSignOut}>Sign out</Button></div>
    </div></main></EntryLayout>;
  }
  // The edge-resolved door, not the hostname guessed in the browser, identifies
  // this case. Push 1 deliberately gives an outsider an ordinary default
  // account for the request; the authorized list is what proves the refusal.
  if (doorAccountId !== "" && accountRead?.status === "ready" && accountValue !== null &&
      !accountValue.accounts.some((account) => account.accountId === doorAccountId)) {
    return <EntryLayout><main className="os-core-gate" data-os-account-door="refused"><div className="os-core-gate-column">
      <span className="os-core-gate-mark" aria-hidden><Mark className="os-ask-mark" /></span>
      <p className="os-core-gate-body">You are not a member of the account that serves this front door.</p>
      <div className="os-core-gate-out"><Button onClick={onSignOut}>Sign out</Button></div>
    </div></main></EntryLayout>;
  }
  if (defaultAccountEntry && accountRead?.status === "ready" && accountValue !== null && accountValue.accounts.length >= 2) {
    return <ChooseAccount value={accountValue} onSignOut={onSignOut} choose={async (accountId) => {
      const outcome = await switchAccount(connection, accountId, { onRefused: accountRead.reload });
      if (outcome.ok) completeAccountSwitch(access?.sessionId ?? "");
      return outcome;
    }} />;
  }

  // Only a reported unconfigured verdict holds the desktop after entry. On
  // any other, everybody enters, whatever their own model access.
  if (readiness?.of("ai")?.state !== "unconfigured") return <>{children}</>;

  // FAIL-CLOSED ON THE LADDER AND ON THE IDENTITY, and only here, where it is
  // the whole question. The cluster IS unconfigured -- that much is decided --
  // but WHO is looking is not, and it decides between the setup screen and the
  // page everybody else gets.
  //
  // `ladderLoaded` and `access` are two INDEPENDENT reads, fired from separate
  // effects in Shell.tsx with no ordering between them, so the ladder landing
  // says nothing about whether the identity has. Reading `access?.role ?? ""`
  // while it is still null would read an OWNER as somebody else and tell them
  // an owner has to set up inference. The shared entry transition above holds
  // the frame until both have landed, unless a window is open: the session
  // clears the identity when its connection goes away or its read fails
  // (useResolvedAccess), and an owner working in a window this screen opened
  // keeps the desk until it is back, rather than losing the window to the
  // other page in the meantime.
  if (ladderLoaded !== true || access === null) return <>{children}</>;
  // EVERYBODY ELSE IS KEPT OUT, with access of their own or without, and with
  // windows open or not: nothing on their page opens one, so there is no act
  // of its own to step aside for.
  if (!exempt) return <ToldVariant onSignOut={onSignOut} />;
  // An owner or developer whose own API key can pay.
  if (keyAnswer === "yes") return <>{children}</>;

  // A HOLD, NOT A PRISON. The gate's own acts OPEN AN APP -- Fleet to pair a
  // machine, Settings to set a provider up -- and a window is drawn by the
  // desk this renders in place of. So while any window is open the desk is
  // drawn and the gate steps aside; close it and the gate returns, unless the
  // door it sent them for is now open.
  //
  // ANY window rather than a named one, because the desk draws all of them and
  // half a desk is not a thing this shell has. That is safe as the whole
  // condition: the stored document never carries windows (state.tsx), so a
  // boot always starts with none, and nothing behind the gate can open one --
  // the only way this is non-empty is an act the person took on this screen.
  if (windowsOpen) return <>{children}</>;

  // Bound once so `bodyFor` below reads the narrowed value: TypeScript does
  // not carry a narrowing through a closure, and the alternative is a non-null
  // assertion at the one place a wrong answer would be silent. Non-null is
  // safe here and nowhere else: the verdict check above returned unless `of`
  // answered.
  const feed = readiness!;
  const couldNotCheck = feed.of("ai")?.unknown.length ?? 0;

  // If the initial wait expires before the passkey read completes, the known
  // setup heading can still appear. The rail needs its own facts and must not
  // present an unknown passkey as a missing one.
  const stops = facts !== null && facts.known ? facts.stops : [];
  const openStop = openStopForGate(stops, override);
  const drawn: Stop[] = stops.map((stop) => ({
    id: stop.id,
    name: stop.name,
    state: drawnState(stop, openStop),
    // SAY IT ONCE (interface rule 7). The inference stop's body IS its
    // sentence enumerated -- three named doors -- so printing the sentence
    // above them puts the same answer on the screen twice and pushes the act
    // below the fold. The widget's rail makes the same exception for the same
    // stop.
    sentence: stop.id === "ai" ? undefined : stop.sentence,
    answer: stop.answer,
    body: bodyFor(stop),
    // A SETTLED STOP IS NOT A DISCLOSURE: a chevron promises something behind
    // it, and one that opens an empty body is worse than no chevron.
    openable: stop.state === "waiting",
  }));

  return (
    <EntryLayout><main className="os-core-gate" data-os-core-gate="setup">
      <div className="os-core-gate-column">
        <span className="os-core-gate-mark" aria-hidden>
          <Mark className="os-ask-mark" />
        </span>
        <h1 className="os-core-gate-head">Set up this cluster</h1>
        <p className="os-core-gate-body">
          Choose how MemQL reaches a model. The rest can wait; this screen goes once one is set up.
        </p>
        {/* THE ONE THING THE VERDICT CANNOT SAY FOR ITSELF (memql#5259). The
            nodes that voted found no door; a node that could not read the
            fleet did not vote, and an owner looking at a held gate deserves to
            know the answer is not every node's. One quiet line, no node ids --
            the Cluster app's Modules detail names them -- and never on a gate
            the voters opened. */}
        {couldNotCheck > 0 ? (
          <p className="os-core-gate-note" data-os-core-gate-unknown>
            {couldNotCheck === 1 ? "One node" : `${couldNotCheck} nodes`} could not read the fleet
            just now, so this may change on its own.
          </p>
        ) : null}
        {drawn.length > 0 ? (
          <Rail
            stops={drawn}
            label="Set up this cluster"
            openStop={openStop}
            onOpenStop={(id) => setOverride(id)}
          />
        ) : null}
        {/* A PERSON'S OWN WAY IN, under the cluster's doors and not among
            them: a key sets nothing up for anybody else, which the line says,
            so it is not one of the stop's doors and the button is not its
            primary act. */}
        {addKey ? (
          <div className="os-core-gate-key">
            <p className="os-core-gate-note">An API key of your own lets you in, and nobody else.</p>
            <Button onClick={addKey}>Add an API key</Button>
          </div>
        ) : null}
        {/* The way out, and it is not one of the acts above. An owner held on
            a surface whose only exit is closing the tab is a small trap; a
            Sign out seated among the stops would read as one of them (rule
            6). So it sits under its own hairline, muted, last. */}
        <div className="os-core-gate-out">
          <Button onClick={onSignOut}>Sign out</Button>
        </div>
      </div>
    </main></EntryLayout>
  );

  function bodyFor(stop: SetupStop) {
    // Only an outstanding stop has a body -- the same rule `openable` states,
    // written once as a guard so a stop that stops being openable cannot keep
    // a body nothing can reach.
    if (stop.state !== "waiting") return undefined;
    if (stop.id === PASSKEY_STOP) return <PasskeyStop identityUrl={facts?.identityUrl ?? ""} />;
    const id = stop.id as ModuleId;
    if (id === "ai") return <InferenceStop />;
    return <ModuleStop id={id} verdict={feed.of(id)} />;
  }
}

/**
 * What everybody but an owner or developer gets while the cluster is not set
 * up (D6; owner's rule 2026-11-25: "they will get this message saying that
 * they need to contact their admins"). The page and its words are the ones
 * release 0.31.40 had, brought back as they were.
 *
 * THE SAME COLUMN, WITH LESS IN IT. Two shapes for one situation would read as
 * two different kinds of problem, which is the argument `.os-setup` already
 * makes about mirroring `.os-rank-refused`.
 *
 * THE HEAD SAYS WHAT IS WRONG, THE SENTENCE SAYS WHAT TO DO. The owner asked
 * that this page tell the person to contact their admin (call of 2026-11-25,
 * 2:39); Jesús chose the words on 2026-11-25. Until then it carried 0.31.40's
 * "An owner or developer has to set up inference before anyone can use it.",
 * which said what had to happen but not who the person should ask. The
 * headline and the sentence do not repeat each other (rule 7).
 *
 * IT DOES NOT NAME THE OWNER. A person's name is not the cluster's to publish,
 * and the sentence is exactly as actionable without one.
 *
 * IT OFFERS NO KEY TO ADD. In 0.31.40 a key of one's own let anybody in, and
 * the page offered adding one. Under the owner's rule it lets in nobody but an
 * owner or developer, so the act would lead nowhere.
 *
 * The third line is the one thing a person on this screen cannot otherwise
 * know: that they do not have to keep reloading. It is true because the
 * readiness feed is live and this component re-renders on it, which is what
 * the "lifts for a reader" case asserts.
 */
function ToldVariant({ onSignOut }: { onSignOut: () => void }) {
  return (
    <EntryLayout><main className="os-core-gate" data-os-core-gate="told">
      <div className="os-core-gate-column">
        <span className="os-core-gate-mark" aria-hidden>
          <Mark className="os-ask-mark" />
        </span>
        <h1 className="os-core-gate-head">MemQL is not set up yet</h1>
        <p className="os-core-gate-body">
          Ask your admin to finish setting up MemQL.
        </p>
        <p className="os-core-gate-note">This page opens by itself once they have.</p>
        <div className="os-core-gate-out">
          <Button onClick={onSignOut}>Sign out</Button>
        </div>
      </div>
    </main></EntryLayout>
  );
}

/**
 * Which stop the gate has open.
 *
 * THE INFERENCE STOP OPENS FIRST HERE, and that is the one place the gate
 * departs from the widget's rail. `openStopFor` opens the first OUTSTANDING
 * stop, which on a fresh cluster is the passkey -- right on a desk, wrong on a
 * surface that exists BECAUSE inference is missing and that nothing else will
 * lift.
 *
 * The passkey-first LAW is untouched: the passkey stop is still first in the
 * rail and still carries the sentence that says why. What moves is the
 * disclosure, to the stop this surface is about. A person who opens another
 * stop keeps it open while it is outstanding, exactly as the widget's rail
 * behaves, and closing the open one is honoured.
 */
function openStopForGate(stops: readonly SetupStop[], override: string | null): string {
  if (override !== null) {
    if (override === "") return "";
    const held = stops.find((s) => s.id === override);
    if (held !== undefined && held.state === "waiting") return override;
  }
  const ai = stops.find((s) => s.id === "ai");
  if (ai !== undefined && ai.state === "waiting") return "ai";
  return stops.find((s) => s.state === "waiting")?.id ?? "";
}
