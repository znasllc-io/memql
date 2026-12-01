import { createRoot } from "react-dom/client";
import { useEffect, useRef } from "react";

import { AccountsApp } from "../src/apps/accounts/AccountsApp";
import { LocalAccountsSettingsStore } from "../src/apps/accounts/settings";
import { PageNavigationProvider } from "../src/kit/pageNavigation";
import { TrailRow } from "../src/kit/TrailRow";
import { setEffectiveCapabilities } from "../src/system/roles";
import { applyPackStyles } from "../src/themes/registry";
import { accountRow, fakeConnection, withSession } from "../test/accounts/harness";
import { accountAccessFixture } from "../test/accountAccessFixture";
import { seededAccessFor } from "../test/seededAccess";
import { installQaConnection } from "./connectionShim";
import "../src/styles/index.css";

// Local fixtures only: every answer is in memory, nothing is sent anywhere.
// Replacing a client account's owner on the People tab (client approval, step 2,
// Task C5). Parameters: who=primary|owner|self (the primary owner outside the
// account, the account's own owner, or the cluster's owner on the PRIMARY
// account, which is handed on with no preview), pending=true (an owner
// invitation is waiting), mode=light|dark, width=narrow. The tab opens itself;
// press "Transfer ownership" to see the panel.
const params = new URLSearchParams(location.search);
document.documentElement.dataset.theme = params.get("mode") === "light" ? "light" : "dark";
document.documentElement.dataset.osTheme = "graphite";
applyPackStyles([]);
setEffectiveCapabilities(seededAccessFor("owner"));
globalThis.fetch = async () => Response.json({ error: "This local fixture does not contact services." }, { status: 403 });

const self = params.get("who") === "self";
const primary = !self && params.get("who") !== "owner";
// On the primary account the reader is its owner, signed in as "me" (withSession).
const owner = { id: self ? "me" : "owner", name: "Dana Reyes", email: "dana@acme.example", role: "owner", apps: [] };
const accountName = self ? "Our Studio" : "Acme Consulting";
const people = [
  owner,
  { id: "ada", name: "Ada Park", email: "ada@acme.example", role: "admin", apps: [] },
  { id: "bo", name: "Bo Chen", email: "bo@acme.example", role: "member", apps: [] },
  { id: "sam", name: "Sam Staff", email: "sam@cluster.example", role: "developer", apps: [], primaryStaff: true, placedBy: "added", placedByName: "Dana Reyes" },
];
const pending = params.get("pending") === "true";
const access = accountAccessFixture({
  accountId: self ? "self" : "a1", primary: self, people, ownerUserId: owner.id,
  ...(primary ? { actorRole: "", inAccount: false, canManageMembers: false, seesPeople: true, canTransfer: true, canReplaceOwner: true } : { canReplaceOwner: false }),
  ownerInvitationPending: pending,
  invitations: pending ? [{ id: "inv-owner", email: "newcomer@acme.example", expiresAt: "2030-01-01T00:00:00Z", groupIds: ["acct-a1"], accountRole: "owner" }] : [],
});
const conn = fakeConnection({
  clientAccountsAll: [accountRow({ id: self ? "self" : "a1", name: accountName, ownerUserId: owner.id })],
  accountAccess: access as never,
  // The primary account is left to the harness, which refuses its preview as the engine does.
  ownerChangePreview: self ? undefined : (call: string) => call.includes('"sam"')
    ? { allowed: false, refusal: "account_transfer_refused: a client account's owner cannot be on the cluster's own staff", rendered: true, notices: [] }
    : { allowed: true, refusal: "", rendered: true, notices: [
      ...(primary ? [{ to: { name: "Dana Reyes", email: "dana@acme.example" }, kind: "owner-replaced-previous", subject: "You are no longer the owner of Acme Consulting", text: "The cluster's owner has handed Acme Consulting to someone else.\nYour place in it is now Developer, so you keep your work." }] : []),
      { to: { name: "Ada Park", email: "ada@acme.example" }, kind: "owner-replaced-new", subject: "You now own Acme Consulting", text: "You are now the owner of Acme Consulting.\nYou can add people, set their roles and hand the account on." },
    ] },
});
Object.assign(conn, { dispatcher: { sendAndWait: async () => ({ identityAdminResult: { ok: true, errorCode: 0, invitationUrl: "https://identity.example.test/invitation?code=example", invitationEmailSent: true } }) } });
installQaConnection(conn);
const memory = new Map<string, string>();
const settings = new LocalAccountsSettingsStore({ getItem: key => memory.get(key) ?? null, setItem: (key, value) => { memory.set(key, value); } });

function Fixture() {
  const content = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const open = setInterval(() => {
      const row = [...document.querySelectorAll("button")].find(b => b.textContent?.includes(accountName));
      if (row) { clearInterval(open); row.click(); setTimeout(() => [...document.querySelectorAll("nav button")].find(b => b.textContent === "People")?.click(), 150); }
    }, 100);
    return () => clearInterval(open);
  }, []);
  return (
    <div className="os-window" role="dialog" aria-label="Accounts" style={{ position: "fixed", inset: 0, maxWidth: params.get("width") === "narrow" ? 390 : undefined, display: "flex", flexDirection: "column" }}>
      <div className="os-window-body">
        <PageNavigationProvider root={content} trail={[]}>
          <TrailRow fallback="Accounts" />
          <div ref={content} className="os-window-content" data-os-window-content>
            <AccountsApp sectionId="accounts" navigate={() => {}} askContext={() => {}} store={settings} />
          </div>
        </PageNavigationProvider>
      </div>
    </div>
  );
}
createRoot(document.getElementById("root")!).render(withSession(<Fixture />));
