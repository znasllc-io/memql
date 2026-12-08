import { useEffect } from "react";
import { createRoot } from "react-dom/client";
import { Result } from "@znasllc-io/memql-sdk-core/client";

import { Shell } from "../src/chrome/Shell";
import { accountSessionPorts } from "../src/chrome/accounts/switchAccount";
import { UNKNOWN_RUNTIME_CONFIG } from "../src/cluster/config";
import { setEffectiveCapabilities } from "../src/system/roles";
import { LocalDesktopStore } from "../src/system/store";
import { applyPackStyles } from "../src/themes/registry";
import { fakeConnection } from "../test/cluster/harness";
import { installSeededAccess, seededAccessFor } from "../test/seededAccess";
import { SEEDED_LADDER } from "../test/seededLadder";
import { installQaConnection } from "./connectionShim";
import { applyReducedMotionFixture } from "./reducedMotion";
import "../src/styles/index.css";

// Visual-only fixture: no credential, installation row or engine write exists.
const params = new URLSearchParams(location.search);
const view = params.get("view") ?? "choose";
const mode = params.get("mode") === "dark" ? "dark" : "light";
document.documentElement.dataset.theme = mode;
document.documentElement.dataset.osTheme = "graphite";
document.documentElement.style.colorScheme = mode;
applyPackStyles([]);
if (params.has("reducedMotion")) applyReducedMotionFixture();

let accounts = [
  { accountId: "self", name: "Primary", primary: true, role: "owner" },
  { accountId: "acme", name: "Acme", primary: false, role: "viewer" },
];
if (view === "empty") accounts = accounts.slice(0, 1);
if (view === "none") accounts = [];
let failedReads = view === "failed" ? 1 : 0;
const rows = (value: unknown[]) => new Result({ data: value } as never);
const capabilities = view === "denied" ? [
  { verb: "read", resource: "app:identity", effect: "allow" as const, source: "user" },
  { verb: "read", resource: "app:settings", effect: "allow" as const, source: "user" },
  { verb: "read", resource: "app:profile", effect: "deny" as const, source: "group" },
] : seededAccessFor("owner");
installSeededAccess("owner");
setEffectiveCapabilities(capabilities);

const connection = fakeConnection({ passkeysForSelf: [] });
Object.assign(connection, {
  onStatusChange: (handler: (event: { status: string; attempt: number; error: string }) => void) => {
    handler({ status: "disconnected", attempt: 0, error: "" });
    return () => {};
  },
});
Object.assign(connection.query, {
  activeRoles: async () => rows(SEEDED_LADDER.map((rung) => ({ ...rung, active: true }))),
  effectiveCapabilitiesForActor: async () => rows([{ ok: true, code: "", role: "owner", userId: "u-1", entries: capabilities }]),
  executeNamed: async (name: string, call: string) => {
    if (name === "myAccounts") {
      if (view === "reading") return new Promise(() => {});
      if (failedReads > 0) { failedReads -= 1; throw new Error("The account read is temporarily unavailable."); }
      const setBy = ["choose", "empty", "none", "failed", "reading", "refused", "door"].includes(view) ? "default" : "chosen";
      return rows([{ accounts, sessionAccountId: accounts[0]?.accountId ?? "", sessionAccountSetBy: setBy }]);
    }
    if (name === "accountSwitch") {
      if (view === "refused") {
        // Keep the fixture list on screen so the refusal is reviewable. The
        // unit suite proves the account read happens again after this refusal.
        throw new Error("account_switch_refused: you are not in that account, or it is no longer active");
      }
      const accountId = /accountId: "([^"]+)"/.exec(call)?.[1] ?? "";
      return rows([{ accountId, setBy: "chosen" }]);
    }
    return rows([]);
  },
});
// Files is deliberately present in the confirmation scene, but its rows are
// not the subject. Any unseeded fixture read returns an empty page rather than
// a missing-method error behind the account question.
const query = new Proxy(connection.query, {
  get(target, property) {
    return Reflect.get(target, property) ?? (async () => rows([]));
  },
});
Object.defineProperty(connection, "query", { value: query });
installQaConnection(connection);
accountSessionPorts.openChannel = () => null;
accountSessionPorts.reload = () => { document.title = "Reload requested — account switch confirmed"; };

const setBy = ["choose", "empty", "none", "failed", "reading", "refused", "door"].includes(view) ? "default" : "chosen";
const config = view === "door"
  ? { ...UNKNOWN_RUNTIME_CONFIG, account: { id: "other", reservedName: "memql.other.example" } }
  : UNKNOWN_RUNTIME_CONFIG;

function clickNamed(name: string): boolean {
  const buttons = [...document.querySelectorAll<HTMLButtonElement>("button")];
  const target = buttons.find((button) => button.getAttribute("aria-label") === name || button.textContent?.trim() === name)
    ?? buttons.find((button) => button.querySelector(".os-row-name")?.textContent === name);
  target?.click();
  return target !== undefined;
}

function ClickDriver() {
  useEffect(() => {
    const sequence = view === "profile" || view === "denied" ? ["Primary: switch accounts"]
      : view === "confirm" ? ["Launcher", "Files", "Primary: switch accounts", "Acme"]
      : view === "completion" || view === "refused" ? ["Continue"]
      : [];
    if (sequence.length === 0) return;
    let index = 0;
    const timer = setInterval(() => {
      if (!clickNamed(sequence[index]!)) return;
      index += 1;
      if (index === sequence.length) clearInterval(timer);
    }, 250);
    return () => clearInterval(timer);
  }, []);
  return null;
}

function Fixture() {
  return <>
    <Shell
      layout={view === "phone" ? "phone" : "desktop"}
      onSignOut={() => { document.title = "Sign out requested"; }}
      access={{ userId: "u-1", primaryEmail: "ada@example.test", role: "owner", roleName: "Owner", rank: 400,
        sessionId: "session-1", sessionAccountId: accounts[0]?.accountId ?? "", sessionAccountSetBy: setBy }}
      config={config}
      ports={{ disableConnection: true, store: new LocalDesktopStore(null), askVoice: null }}
    />
    <ClickDriver />
  </>;
}

const mobile = new URL(location.href);
mobile.searchParams.delete("width");
createRoot(document.getElementById("root")!).render(params.get("width") === "mobile"
  ? <iframe title="Phone account switching preview" src={mobile.toString()} style={{ width: 390, height: "100dvh", border: 0 }} />
  : <Fixture />);
