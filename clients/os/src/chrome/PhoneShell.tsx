import { AccountAvatar } from "./AccountAvatar";
import { appDestination } from "../system/appDestinations";
import { StorageWarning } from "../cluster/storage/StorageHealth";
import { useRef, useState } from "react";
import { ArrowLeft, LayoutGrid, LogOut } from "lucide-react";

import { useAsk } from "../ask/AskProvider";
import { AskSheet } from "../ask/AskSheet";
import { ConnectionNotice } from "../kit/ConnectionNotice";
import { DialogFrame } from "../kit/DialogFrame";
import { ProvenanceDot } from "../kit";
import { AccountsPanel } from "./accounts/AccountsPanel";
import { IconButton } from "../kit/IconButton";
import { PageNavigationProvider } from "../kit/pageNavigation";
import { TrailRow } from "../kit/TrailRow";
import { PageContent } from "../kit/PageContent";
import {
  canConfigure,
  gateFor,
  markToneFor,
  SurfaceUnconfigured,
} from "../kit/ReadinessStates";
import { MODULE_DESCRIPTIONS } from "../system/modules";
import {
  allRequirementsFor,
  appsFor,
  listedAppsFor,
  canOpen,
  requirementsFor,
  sectionsFor,
} from "../system/registry";
import { useSession } from "./access";
import { useAppSetupMark } from "./useAppSetupMark";
import { Mark } from "./Mark";
import { useOs } from "./state";
import { WindowErrorBoundary } from "./WindowErrorBoundary";
import { useWindowAsk } from "./windowAsk";

// Phone chrome (spec D13): no desks, no windows, no pins. The Launcher
// grid is home; an app opens full screen, one at a time, with its section
// nav as a top strip; Ask fills the content area; the picture opens Profile.

export function PhoneShell({ onSignOut }: { onSignOut: () => void }) {
  const { registry, actorRole } = useOs();
  const { canAsk, openAsk, sheet } = useAsk();
  const [currentAppId, setCurrentAppId] = useState<string | null>(null);
  const [sectionId, setSectionId] = useState("");
  const [intent, setIntent] = useState<{ id: string; payload: Record<string, unknown> }>();
  const pageRoot = useRef<HTMLElement>(null);

  const apps = appsFor(registry);
  const current = currentAppId ? apps.find((a) => a.id === currentAppId) ?? null : null;
  const sections = current ? sectionsFor(current) : [];
  const activeSection = sections.find((s) => s.id === sectionId) ?? sections[0];
  // What the open app noted rides on the orb's Ask; noting never opens.
  const appAsk = useWindowAsk(current ? `app:${current.id}${activeSection ? ` section:${activeSection.id}` : ""}` : "");

  // The same two gates the window frame computes, for the same reasons -- see
  // WindowFrame.tsx. The phone has no gear, so the mark rides on the Settings
  // entry of the section strip and nowhere else.
  const { readiness, accounts } = useSession();
  const accountList = accounts?.value?.accounts ?? [];
  const currentAccount = accountList.find((account) => account.accountId === accounts?.value?.sessionAccountId);
  const showAccount = !current && accountList.length >= 2 && currentAccount !== undefined;
  const [accountsOpen, setAccountsOpen] = useState(false);
  const sectionReqs = current
    ? requirementsFor(current, activeSection?.id ?? "")
    : { requires: [], wants: [] };
  const gate = gateFor(readiness, sectionReqs.requires, sectionReqs.wants);
  const appReqs = current ? allRequirementsFor(current) : { requires: [], wants: [] };
  const appGate = gateFor(readiness, appReqs.requires, appReqs.wants);
  const { settingsTone, reportSetupState } = useAppSetupMark(current?.id ?? "", current ? markToneFor(appGate) : null);
  // The dot inside a button is DECORATIVE and the button says the state
  // itself: a labelled role="img" nested in a button appends to the button's
  // accessible name, so "Settings" would announce as "Settings Email is
  // not set up" -- the right information in a shape nothing can match on.
  const settingsStatePhrase = settingsTone === "needsSetup" ? "not set up" : "partly set up";
  const unmetIsSectionOnly = gate.unmet.some((id) => !(current?.needs ?? []).includes(id));

  function open(appId: string, section = "", payload?: Record<string, unknown>) {
    const destination = appDestination(appId, section);
    appId = destination.appId;
    section = destination.sectionId ?? "";
    if (!canOpen(registry, appId)) return;
    const manifest = registry.apps.find(app => app.id === appId);
    if (section && manifest?.sections?.length && !sectionsFor(manifest).some(item => item.id === section)) return;
    setCurrentAppId(appId);
    setSectionId(section);
    setIntent(payload ? { id: crypto.randomUUID(), payload } : undefined);
  }

  return (
    <div className="os-phone" data-os-phone>
      <header className="os-phone-bar">
        {current ? (
          <button
            type="button"
            className="os-icon-button"
            aria-label="Back to home"
            onClick={() => setCurrentAppId(null)}
          >
            <ArrowLeft size={16} aria-hidden />
          </button>
        ) : (
          <Mark className="os-phone-mark" />
        )}
        {showAccount && currentAccount ? <button
          type="button"
          className="os-phone-title os-phone-account"
          aria-label={`${currentAccount.name}: switch accounts`}
          onClick={() => {
            if (canOpen(registry, "profile")) open("profile", "accounts");
            else setAccountsOpen(true);
          }}
        >{currentAccount.name}</button> : <span className="os-phone-title">{current ? current.name : currentAccount && accountList.length >= 2 ? currentAccount.name : "MemQL OS"}</span>}
        <ConnectionNotice className="os-phone-connection" retryLabel="Retry" />
        {canOpen(registry, "profile") ? <button type="button" className="os-avatar-button" aria-label="Open Profile"
          onClick={() => open("profile")}><AccountAvatar /></button>
          : <IconButton label="Sign out" className="os-avatar-button" onClick={onSignOut}><LogOut size={18} aria-hidden /></IconButton>}
      </header>
      <div className="os-phone-content">
      <div className="os-phone-page" inert={sheet.open}>
      {!(current?.id === "cluster" && activeSection?.id === "readiness") ? <StorageWarning inline onReview={apps.some((app) => app.id === "cluster") ? () => open("cluster", "readiness", { storageWarning: true }) : undefined} /> : null}
      {current ? (
        <PageContent as="main" className="os-phone-app" ref={pageRoot}>
          <PageNavigationProvider key={current.id} root={pageRoot} scope={activeSection?.id ?? ""} trail={[]}>
            {sections.length > 1 ? (
              <nav className="os-phone-sections" aria-label={`${current.name} sections`}>
                {sections.filter((section) => !section.parent).map((section) => (
                  <button
                    key={section.id}
                    type="button"
                    className="os-phone-section"
                    data-os-scroll-navigation="reset"
                    data-os-setup={
                      settingsTone && section.id === current.settingsSection ? "" : undefined
                    }
                    aria-label={
                      settingsTone && section.id === current.settingsSection
                        ? `${section.name}, ${current.name} is ${settingsStatePhrase}`
                        : undefined
                    }
                    aria-current={section.id === (activeSection?.parent ?? activeSection?.id) ? "page" : undefined}
                    onClick={() => setSectionId(section.id)}
                  >
                    {section.name}
                    {settingsTone && section.id === current.settingsSection ? (
                      <ProvenanceDot tone={settingsTone} />
                    ) : null}
                  </button>
                ))}
              </nav>
            ) : null}
            <TrailRow fallback={activeSection?.name ?? current.name} history={current.browserHistory === true} />
            {gate.state === "unconfigured" ? (
              <SurfaceUnconfigured
                surface={unmetIsSectionOnly ? (activeSection?.name ?? current.name) : current.name}
                unmet={gate.unmet}
                descriptions={MODULE_DESCRIPTIONS}
                canSetUp={canConfigure(actorRole)}
                onSetUp={() => setSectionId(current.settingsSection)}
              />
            ) : (
              <WindowErrorBoundary key={current.id} app={current.id} section={activeSection?.id ?? ""}>
                <current.component
                  sectionId={activeSection?.id ?? ""}
                  intent={intent}
                  consumeIntent={id => setIntent(current => current?.id === id ? undefined : current)}
                  reportSetupState={reportSetupState}
                  navigate={setSectionId}
                  askContext={appAsk.askContext}
                  askAbout={appAsk.askAbout}
                />
              </WindowErrorBoundary>
            )}
          </PageNavigationProvider>
        </PageContent>
      ) : (
        <main className="os-phone-home">
          {listedAppsFor(registry).map((app) => {
            const Icon = app.icon;
            return (
              <button key={app.id} type="button" className="os-tile" onClick={() => open(app.id)}>
                <span><Icon size={26} aria-hidden /></span>
                <span>{app.name}</span>
              </button>
            );
          })}
        </main>
      )}
      <footer className="os-phone-tabbar">
        <button
          type="button"
          className="os-icon-button"
          aria-label="Home"
          aria-current={!current || undefined}
          onClick={() => setCurrentAppId(null)}
        >
          <LayoutGrid size={20} aria-hidden />
        </button>
        {canAsk && <button type="button" className="os-ask-orb" aria-label="Ask" onClick={() => openAsk(current ? appAsk.contextTag() : null)}>
          <Mark className="os-ask-mark" />
        </button>}
      </footer>
      </div>
      {accountsOpen ? <DialogFrame title="Accounts" closeLabel="Close accounts" onDismiss={() => setAccountsOpen(false)}>
        <AccountsPanel />
      </DialogFrame> : null}
      <AskSheet embedded onOpenApp={open} />
      </div>
    </div>
  );
}
