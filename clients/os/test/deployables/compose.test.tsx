import { render, screen, waitFor, within } from "@testing-library/react";
import { act } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown }));

// The connection is a module-level context read and its provider dials a real
// websocket, so the hook is replaced rather than the provider mounted.
vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
}));

import type { Row } from "@znasllc-io/memql-sdk-core/client";

import { ComposePage, type ComposePageProps } from "../../src/apps/deployables/page/ComposePage";
import { ALL_PARTS } from "../../src/apps/deployables/parts";
import { DeployablesApp } from "../../src/apps/deployables/DeployablesApp";
import { everyOtherAppSkipped } from "../../src/apps/deployables/packages/calls";
import { packageFromRow, deploymentFromRow, DEPLOYMENT_CONCEPT } from "../../src/apps/deployables/packages/rows";
import { LocalDeployablesSettingsStore } from "../../src/apps/deployables/settings";
import {
  artifactRow,
  click,
  emit,
  fakeConnection as harnessConnection,
  githubGrantRow,
  repositoriesReply,
  repositoryFixture,
  siteRow,
  STORE,
  previewReadinessRow,
  probeReply,
  withSession,
  zipReply,
  type FakeConnection,
  type FakeSeed,
} from "./harness";
import { readTheBar } from "../readTheBar";
import { seededAccessWithout } from "../seededAccess";
import type { EffectiveCapability } from "../../src/system/roles";

// The compose flow (epic memql#4885, task memql#4891): the five stops as
// INPUTS -- the probes the Source stop runs, the credential picker, the
// placements the Where-it-lives stop asks for, and the two clicks a first
// deploy takes (design D5).
//
// ===========================================================================
// WHAT IS ASSERTED, AND AGAINST WHAT
// ===========================================================================
// Everything goes through `connection.query` and `connection.subscriptions`
// exactly as production does, so the real LiveCollection, the real
// projections and the real GENERATED BUILDERS all run -- a suite that stubbed
// `query.sourceProbe` would record its arguments and never render the call,
// which is how a feature ships green and fails at parse on every call. The
// assertions are what a person SEES (a sentence, a control, a rail state) and
// what reached the WIRE (the call string), never a `.value`.
//
// ===========================================================================
// THE THREE PARKED CASES
// ===========================================================================
// The retired confirm gate's three assertions are turned on here under their
// exact former titles. Their reasoning is inherited unchanged: a hostname is
// chosen at a deployable's FIRST deploy and remembered on its site row, so
// the address is asked for only where it has never been answered -- which is
// the difference between a gate that protects somebody and a gate they learn
// to click past.

function memStore() {
  const data = new Map<string, string>();
  // SOURCE GROUPS START COLLAPSED IN PRODUCTION (epic memql#4937 follow-up),
  // and every assertion in this file is about what the list SHOWS rather than
  // about the disclosure -- so the group is seeded open, which is the
  // precondition those tests were written under. The default itself is
  // asserted in list.test.tsx ("collapsed until you open it"), where it
  // belongs.
  const seeded = { version: 1, density: "comfortable", expandedSources: ["pkg:pkg-acme"] };
  data.set("memql-os-deployables-v1", JSON.stringify(seeded));
  return new LocalDeployablesSettingsStore({
    getItem: (k) => data.get(k) ?? null,
    setItem: (k, v) => void data.set(k, v),
  });
}

function mount(
  connection: FakeConnection | null,
  opts: { role?: string; section?: string; capabilities?: EffectiveCapability[] } = {},
) {
  h.connection = connection;
  return render(
    withSession(
      <DeployablesApp
        sectionId={opts.section ?? "deployables"}
        navigate={vi.fn()}
        askContext={vi.fn()}
        store={memStore()}
      />,
      { role: opts.role ?? "owner", userId: "u-me", capabilities: opts.capabilities },
    ),
  );
}

/**
 * Open Add a deployable, and answer with the compose region plus its render.
 *
 * The RENDER comes back because a couple of cases mount TWICE in one test (a
 * cluster owner and then an admin, say), and RTL's cleanup runs between
 * tests rather than within one -- a second mount without unmounting the first
 * leaves two regions with the same name and every query becomes ambiguous.
 */
async function compose(
  connection: FakeConnection,
  opts: { role?: string; capabilities?: EffectiveCapability[] } = {},
): Promise<{ region: HTMLElement; view: ReturnType<typeof render> }> {
  const view = mount(connection, opts);
  await click(await screen.findByRole("button", { name: /Add a deployable/ }));
  return { region: await screen.findByRole("region", { name: "Add a deployable" }), view };
}

async function chooseSource(region: HTMLElement, name: RegExp): Promise<void> {
  await click(within(region).getByRole("radio", { name }));
}

/** Choose a repository returned under the person's GitHub grant. */
async function chooseRepository(region: HTMLElement): Promise<void> {
  await chooseSource(region, /A repository/);
  await click(await within(region).findByRole("button", { name: /^@octocat Connected/ }));
  await click(await within(region).findByRole("button", { name: /^acme Organization/i }));
  await click(await within(region).findByRole("button", { name: /storefront/ }));
}

/** Follow the wizard to its address step without writing anything. */
async function openAddresses(): Promise<void> {
  if (forwardAct("Continue")) {
    await readTheBar();
    await click(forwardAct("Continue"));
  }
  if (forwardAct("Choose addresses")) {
    await readTheBar();
    await click(forwardAct("Choose addresses"));
  } else await click(screen.getByRole("button", { name: /^Address/ }));
}

/** Type into a field by its accessible name, the way a person would. */
async function fill(label: string, value: string): Promise<void> {
  if (!screen.queryByLabelText(label) && label.startsWith("The name ")) await openAddresses();
  const input = screen.getByLabelText(label) as HTMLInputElement;
  await act(async () => {
    const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    setter.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

/** Choose an option of a kit Select by its accessible name. */
async function choose(label: string, option: string | RegExp): Promise<void> {
  await click(screen.getByLabelText(label));
  await click(await screen.findByRole("option", { name: option }));
}

/**
 * A source's page, from the Sources tab. An app a source declares and has not
 * deployed, and a run parked at its gate, are facts about the SOURCE -- so its
 * page is where they are reached, not a row wedged into the deployables list.
 */
async function openSourcePage(name: string): Promise<HTMLElement> {
  await click(await screen.findByRole("button", { name: (label) => label.startsWith(`Open ${name},`) }));
  return screen.findByRole("region", { name: /^Source / });
}

function railStates(region: HTMLElement): (string | null)[] {
  const rail = within(region).getByRole("list", { name: "Deployable setup progress" });
  return [...rail.querySelectorAll(":scope > li")].map((li) => li.getAttribute("data-state"));
}

beforeEach(() => {
  h.connection = null;
  // A fake Date, so reading a bar costs nothing: the address check and the
  // reads run on real timers.
  vi.useFakeTimers({ toFake: ["Date"] });
});
afterEach(() => {
  vi.useRealTimers();
});

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

const REPO = "https://github.com/acme/storefront";
const URL_FIELD = "The repository this deployable is built from";
const NAME_FIELD = "What this deployable is called";
const GRANT = githubGrantRow({ id: "cred-acme", login: "octocat" });

/** Only this compose suite starts with a connected account; other suites retain their own defaults. */
function fakeConnection(seed: FakeSeed = {}): FakeConnection {
  return harnessConnection({
    credentials: [GRANT],
    repositories: repositoriesReply({ repositories: [repositoryFixture({ fullName: "acme/storefront" })] }),
    // The action response and subsequent live row name the same run.
    deployResult: { deploymentId: "dep-1", status: "awaiting_confirm", awaitingConfirm: "true" } as Row,
    ...seed,
  });
}

const REPORT = {
  name: "acme",
  formatVersion: 1,
  deployables: [
    {
      name: "storefront",
      kind: "spa",
      path: "clients/web",
      buildPlan: "already built: dist",
      output: "dist",
      prebuilt: true,
    },
  ],
  dslDomains: [],
  problems: [],
  ok: true,
};

/** The run `packageDeploy(confirm: false)` parks. */
function parkedRun(packageId: string, over: Record<string, unknown> = {}): Row {
  return {
    id: "dep-1",
    packageId,
    sourceVersion: "cccccccccccccccccccc",
    status: "awaiting_confirm",
    report: REPORT,
    dslVersion: "",
    deployables: [],
    snapshotArtifactId: "",
    buildLogTail: "",
    error: null,
    requestedBy: "u-me",
    startedAt: "2026-09-01T13:00:00Z",
    finishedAt: "",
    createdAt: "2026-09-01T13:00:00Z",
    ...over,
  } as unknown as Row;
}

/** A source declaring TWO apps, so "skip one" is expressible. */
const REPORT_TWO = {
  ...REPORT,
  deployables: [
    ...REPORT.deployables,
    { name: "web", kind: "spa", path: "clients/marketing", buildPlan: "already built: dist", output: "dist", prebuilt: true },
  ],
};

/** REPORT_TWO with its first app a storefront, the one kind that can be refused going live. */
const REPORT_STOREFRONT = {
  ...REPORT_TWO,
  deployables: REPORT_TWO.deployables.map((d) =>
    d.name === "storefront" ? { ...d, kind: "shopify_storefront", binding: { store: "acme.myshopify.com" } } : d,
  ),
};

/** A source added days ago, already on the list. */
const ACME: Row = {
  id: "pkg-acme",
  ownerUserId: "u-me",
  name: "acme",
  sourceKind: "repo",
  repoUrl: REPO,
  repoRef: "main",
  credentialId: "",
  artifactId: "",
  deployedVersion: "",
  latestKnownVersion: "",
  updateAvailable: false,
  status: "active",
  createdAt: "2026-09-01T10:00:00Z",
} as unknown as Row;

const ZIP = artifactRow({ id: "artifact-zip", title: "storefront-build.zip" });

/** The id `createPackage` minted, read back off the wire. */
function mintedPackageId(connection: FakeConnection): string {
  return /packageId: "([^"]*)"/.exec(connection.callsNamed("packageDeploy")[0] ?? connection.callsNamed("createPackage")[0] ?? "")?.[1] ?? "";
}

// ---------------------------------------------------------------------------
// A repository, probed
// ---------------------------------------------------------------------------


/**
 * The compose flow's forward act, on the BAR (epic memql#4937, rule 12).
 *
 * It was in the Head, at the top of the flow, so answering a long Source stop
 * meant scrolling back UP to continue -- which is the complaint this epic
 * started from. Cancel sits beside it, so leaving is as reachable as
 * continuing.
 *
 * AND IT IS ABSENT RATHER THAN DISABLED when there is more to answer: a
 * disabled control is one somebody has to read past to learn it is not for
 * them yet, and the bar says what is still needed instead.
 */
function forwardAct(name: string): HTMLButtonElement | null {
  const acts = document.querySelector(".os-actbar-acts");
  if (acts === null) return null;
  const hit = [...acts.querySelectorAll("button")].find((b) => (b.textContent ?? "").trim() === name);
  return (hit as HTMLButtonElement | undefined) ?? null;
}

/**
 * The forward act, once it is offered.
 *
 * Deploy (and, on the hand-made path, Analyze) waits on the cluster's answer
 * about the address (2026-09-05, D7): the check runs a beat after typing and
 * the act is absent until it comes back, which is the whole point of the
 * check. A test that clicks in the same tick as it types is clicking the
 * state the design exists to prevent.
 */
async function forward(name: string): Promise<HTMLButtonElement> {
  // Saving persists a new repository source; analysis is a separate act.
  await waitFor(() => expect(forwardAct(name)).toBeTruthy());
  // The act joined a bar that has just changed, and such a bar takes no press
  // for a moment (kit ActionBar): read it first, as a person does.
  await readTheBar();
  return forwardAct(name)!;
}

/** The address line's verdict, as the person reads it. */
function verdict(region: HTMLElement): string {
  return [...region.querySelectorAll(".os-stop-verdict")].map((el) => el.textContent ?? "").join(" | ");
}

describe("the compose flow: the Source stop's probe", () => {
  it("says a public repository is public, and names the branch it will follow", async () => {
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);

    expect(await within(region).findByText("public, default branch main")).toBeTruthy();
    // The picker carries its personal grant even when the chosen repository is public.
    expect(connection.callsNamed("sourceProbe")).toEqual([`builtin sourceProbe(repoUrl: "${REPO}", credentialId: "cred-acme", connectionId: "source-cred-acme-i-acme")`]);
    // Nothing is parked: saving is reachable; analysis follows explicit persistence.
    await fill(NAME_FIELD, "storefront");
    expect(forwardAct("Analyze")).toBeTruthy();
    expect(connection.callsNamed("createPackage")).toHaveLength(0);
    expect(connection.callsNamed("packageDeploy")).toHaveLength(0);
  });

  it("parks a repository the connected account cannot reach", async () => {
    const connection = fakeConnection({
      sourceProbe: { "": probeReply({ reachable: false, reason: "not_found_or_private" }) },
      credentials: [GRANT],
    });
    const { region } = await compose(connection);
    await chooseRepository(region);

    expect(await within(region).findByText("private, or not there", { selector: '[role="status"]' })).toBeTruthy();
    expect(connection.callsNamed("sourceCredentialCreate")).toHaveLength(0);
    // A definite refusal remains visible on Configuration and prevents Analyze;
    // the user's selected repository and editable configuration stay intact.
    expect(forwardAct("Continue")).toBeNull();
    expect(within(region).getByLabelText(NAME_FIELD)).toBeTruthy();
    expect(forwardAct("Analyze")).toBeNull();
  });

  it("shows an authorization refusal for the chosen GitHub account", async () => {
    const connection = fakeConnection({
      sourceProbe: {
        "": probeReply({ reachable: false, reason: "not_found_or_private" }),
        "cred-acme": probeReply({ reachable: false, reason: "credential_cannot_see_it" }),
      },
      credentials: [GRANT],
    });
    const { region } = await compose(connection);
    await chooseRepository(region);
    expect(await within(region).findByText("this token cannot see it", { selector: '[role="status"]' })).toBeTruthy();
    expect(connection.callsNamed("sourceProbe")).toContain(
      `builtin sourceProbe(repoUrl: "${REPO}", credentialId: "cred-acme", connectionId: "source-cred-acme-i-acme")`,
    );
  });

  it("requires reconnection for a credential this cluster refuses to resolve", async () => {
    for (const reason of ["credential_not_found", "credential_revoked"] as const) {
      const connection = fakeConnection({ sourceProbe: { "": probeReply({ reachable: false, reason }) } });
      const { region, view } = await compose(connection);
      await chooseRepository(region);
      expect(await within(region).findByText("This source needs attention.")).toBeTruthy();
      expect(within(region).getByText("Go Back to choose another organization or GitHub account.")).toBeTruthy();
      expect(forwardAct("Continue")).toBeNull();
      view.unmount();
    }
  });

  it("says it is rate-limited and lets the deploy go ahead anyway", async () => {
    const connection = fakeConnection({
      sourceProbe: { "": probeReply({ reachable: false, defaultBranch: "", reason: "rate_limited" }) },
    });
    const { region } = await compose(connection);
    await chooseRepository(region);

    expect(await within(region).findByText(/rate-limiting this cluster/)).toBeTruthy();
    await fill(NAME_FIELD, "storefront");
    // An answer about the PROBE, not about the repository: nothing parks.
    expect(railStates(region)[0]).toBe("complete");
    expect(forwardAct("Analyze")).toBeTruthy();
  });

  it("does not block saving on a probe that could not run, and shows the server's sentence", async () => {
    // Design H: the fetch is the authority and the probe is a courtesy. A
    // probe that threw must not stop somebody deploying a public repository.
    const connection = fakeConnection({ sourceProbeError: "source_unreadable: api.github.com is unreachable" });
    const { region } = await compose(connection);
    await chooseRepository(region);

    expect(await within(region).findByText("source_unreadable: api.github.com is unreachable")).toBeTruthy();
    // A transient probe failure remains visible on Configuration with retry.
    expect(within(region).getByRole("button", { name: "Try again" })).toBeTruthy();
    await fill(NAME_FIELD, "storefront");
    expect(forwardAct("Analyze")).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// A zip in Files
// ---------------------------------------------------------------------------

describe("the compose flow: a zip in Files", () => {
  it("takes the PACKAGE path for a zip with a manifest at its root", async () => {
    const connection = fakeConnection({
      artifacts: [ZIP],
      artifactProbe: { "artifact-zip": zipReply({ isPackage: true }) },
    });
    const { region } = await compose(connection);
    await chooseSource(region, /A zip in Files/);
    await click(await within(region).findByText("storefront-build.zip"));

    expect(await within(region).findByText(/a package -- 12 files/)).toBeTruthy();
    expect(connection.callsNamed("artifactProbe")).toEqual(['builtin artifactProbe(artifactId: "artifact-zip")']);
    // No kind is asked for: a package declares each app's kind in its manifest.
    expect(within(region).queryByLabelText("What kind of deployable this is")).toBeNull();
  });

  it("takes the HAND-MADE path for a built site, and asks for the kind", async () => {
    const connection = fakeConnection({
      artifacts: [ZIP],
      artifactProbe: { "artifact-zip": zipReply({ isBuiltSite: true }) },
    });
    const { region } = await compose(connection);
    await chooseSource(region, /A zip in Files/);
    await click(await within(region).findByText("storefront-build.zip"));

    expect(await within(region).findByText(/a built site -- index.html at the root/)).toBeTruthy();
    expect(within(region).getByLabelText("What kind of deployable this is")).toBeTruthy();
    // The picker offers supported kinds without unrelated platform commentary.
    expect(within(region).queryByText(/Android, iOS and macOS builds are not deployables/)).toBeNull();
  });

  it("creates the draft at Analyze and publishes the zip at Deploy", async () => {
    const connection = fakeConnection({
      artifacts: [ZIP],
      artifactProbe: { "artifact-zip": zipReply({ isBuiltSite: true }) },
    });
    const { region } = await compose(connection);
    await chooseSource(region, /A zip in Files/);
    await click(await within(region).findByText("storefront-build.zip"));
    await choose("What kind of deployable this is", "Single-page app");
    await fill(NAME_FIELD, "Landing page");

    // Build reads SKIPPED before anything runs: a built site IS its output.
    expect(railStates(region)[4]).toBe("skipped");
    await click(within(region).getByRole("button", { name: /^Build/ }));
    expect(within(region).getByText("its built output is in the source")).toBeTruthy();
    await click(within(region).getByRole("button", { name: /^Zip/ }));
    await openAddresses();

    // A GENERATED ADDRESS, for when it should say nothing about what it
    // serves. It fills the same field rather than replacing it, so it is a
    // starting point like the suggestion and not a decision.
    const generate = within(region).getByRole("button", { name: /Generate an address for Landing page/ });
    await click(generate);
    const field = within(region).getByLabelText("The name Landing page answers at") as HTMLInputElement;
    expect(field.value).toMatch(/^[a-z]+-[a-z]+$/);

    await fill("The name Landing page answers at", "landing");
    // THE FLOOR'S TWO VERBS AND ITS ONE BUTTON. Nothing is written before
    // Analyze, so the way out is CANCEL -- and it is a text action: the button
    // is what happens next.
    const floorNow = () => [...document.querySelectorAll(".os-actbar-acts button")].map((b) => [(b.textContent ?? "").trim(), b.classList.contains("os-actbar-text")]);
    await waitFor(() => expect(forwardAct("Analyze")).toBeTruthy());
    expect(floorNow()).toEqual([["Cancel", true], ["Analyze", false]]);
    await click(await forward("Analyze"));

    const create = connection.callsNamed("createSite")[0] ?? "";
    expect(create).toContain('hostname: "landing.memql.example.com"');
    expect(create).toContain('kind: "spa"');
    expect(create).toContain('status: "draft"');
    // Nothing has been published yet: the zip is deployed by the next click.
    expect(connection.callsNamed("sitePublishFromArtifact")).toHaveLength(0);

    await waitFor(() => expect(forwardAct("Deploy")).toBeTruthy());
    // The draft exists now, so going would KEEP it: the word is Leave.
    expect(floorNow()).toEqual([["Leave", true], ["Deploy", false]]);
    await click(await forward("Deploy"));
    expect(connection.callsNamed("sitePublishFromArtifact")[0]).toContain('artifactId: "artifact-zip"');
    // THE OUTCOME IS THE BAR'S NOW, not a notice in the panel: it used to be
    // said in both places, and the act sat on the notice while the bar offered
    // Cancel (DESIGN.md rule 12).
    await waitFor(() =>
      expect((document.querySelector(".os-actbar")?.textContent ?? "")).toContain("in place at landing.memql.example.com, not live yet"),
    );
    expect((document.querySelector(".os-actbar-word")?.textContent ?? "").trim()).toBe("Built");
    // Finished: going live is the button, and Done is the text beside it.
    expect(floorNow()).toEqual([["Done", true], ["Go live", false]]);
  });

  it("says what a zip that is NEITHER is, and does not continue", async () => {
    const connection = fakeConnection({
      artifacts: [ZIP],
      artifactProbe: { "artifact-zip": zipReply({ fileCount: 3 }) },
    });
    const { region } = await compose(connection);
    await chooseSource(region, /A zip in Files/);
    await click(await within(region).findByText("storefront-build.zip"));

    expect(await within(region).findByText(/This zip holds 3 files/)).toBeTruthy();
    expect(forwardAct("Analyze")).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// Pushed by your CI
// ---------------------------------------------------------------------------

describe("the compose flow: pushed by your CI", () => {
  it("is a cluster owner's answer, and nobody else's", async () => {
    const { region: owner, view } = await compose(fakeConnection({}), { role: "owner" });
    expect(within(owner).getByRole("radio", { name: /Pushed by your CI/ })).toBeTruthy();
    view.unmount();

    // A DEVELOPER, not an admin: the parts of Deployables are seeded on owner
    // and developer (epic memql#5289), so a developer composes and an admin
    // never reaches this flow at all. CI push is the one answer that stays a
    // cluster owner's rung rather than a part.
    const { region: developer } = await compose(fakeConnection({}), { role: "developer" });
    expect(within(developer).queryByRole("radio", { name: /Pushed by your CI/ })).toBeNull();
    // ...and the other two ARE offered, so the absence is about the rung
    // rather than about the stop having failed to render.
    expect(within(developer).getByRole("radio", { name: /A repository/ })).toBeTruthy();
  });

  it("shows the site id, the bundle route and the mint command after Analyze", async () => {
    const connection = fakeConnection({});
    const { region } = await compose(connection);
    await chooseSource(region, /Pushed by your CI/);
    await fill(NAME_FIELD, "Marketing site");
    await choose("What kind of deployable this is", "Website");
    await fill("The name Marketing site answers at", "marketing");
    await click(await forward("Analyze"));

    // The draft was created at the address chosen on the Where-it-lives stop,
    // with the placeholder bundle the convention records.
    const create = connection.callsNamed("createSite")[0] ?? "";
    expect(create).toContain('hostname: "marketing.memql.example.com"');
    expect(create).toContain('status: "draft"');
    expect(create).toContain("/pending/");
    // Ownership is part of the create, so no untied row exists between two writes.
    expect(create).toContain('accountId: "self"');
    expect(create).not.toContain("ownerUserId");
    expect(connection.callsNamed("updateSiteAccount")).toHaveLength(0);

    expect(await within(region).findByText(/^POST https:\/\/api\.memql\.example\.com\/sites\/[^/]+\/bundles$/)).toBeTruthy();
    expect(
      within(region).getByText(/memql service-account-token mint --label marketing-site-ci --subject system:ci-publish/),
    ).toBeTruthy();
    // CHOSEN ONCE: the address is now a fact, not a field. Editing a slug
    // `createSite` has already claimed would change nothing.
    expect(within(region).queryByLabelText("The name Marketing site answers at")).toBeNull();
    // It reads on the Address step's own line as that step's answer, and at
    // the Live step as the fact it became.
    expect(within(region).getAllByText("marketing.memql.example.com").length).toBeGreaterThan(0);
    expect(document.querySelector(".os-actbar-word")?.textContent).toBe("Waiting for CI");
    expect(railStates(region)[5]).toBe("open");
    // Nothing is deployed from here: the Live stop is what waits.
    expect(forwardAct("Deploy")).toBeNull();
    expect(within(region).getByText(/Waiting for the first push from your CI/)).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// Where each app will live -- the three cases parked by memql#4889
// ---------------------------------------------------------------------------

/** Compose a repository source through Analyze, and land on the parked run. */
async function analyzed(
  seed: FakeSeed = {},
  opts: { role?: string; capabilities?: EffectiveCapability[] } = {},
): Promise<{ connection: FakeConnection; region: HTMLElement; view: ReturnType<typeof render> }> {
  const connection = fakeConnection({ sourceProbe: { "": probeReply() }, ...seed });
  const { region, view } = await compose(connection, opts);
  await chooseRepository(region);
  await fill(NAME_FIELD, "acme");
  await click(await forward("Analyze"));
  await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(mintedPackageId(connection)), "NODE_CREATED");
  await within(region).findByText("clients/web");
  return { connection, region, view };
}

describe("the compose flow: where each app will live", () => {
  it("inherits late account defaults, follows account and slug changes, and preserves explicit blanks", async () => {
    const { connection } = await analyzed({ accounts: [{ id: "self", name: "Studio", status: "active" }, { id: "beta", name: "Beta", status: "active", domains: ["beta.test"], defaultDomain: "beta.test" }] });
    await fill("The name storefront answers at", "shop");
    const domain = () => screen.getByLabelText("A domain of the client's own for storefront") as HTMLInputElement;
    expect(domain().value).toBe("");
    await act(async () => connection.subscriptions.emit("v1:accounts:account", { id: "self", name: "Studio", status: "active", domains: ["studio.test"], defaultDomain: "studio.test" }));
    await waitFor(() => expect(domain().value).toBe("shop.studio.test"));
    await fill("The name storefront answers at", "docs");
    expect(domain().value).toBe("docs.studio.test");
    await choose("The account storefront is for", "Beta");
    expect(domain().value).toBe("docs.beta.test");
    await fill("A domain of the client's own for storefront", "");
    await fill("The name storefront answers at", "shop");
    expect(domain().value).toBe("");
    await click(await forward("Deploy"));
    expect(connection.callsNamed("packageDeploy")[1]).toContain('domains: []');
  });

  it("sends the inherited domain in the deployment placement", async () => {
    const { connection } = await analyzed({ accounts: [{ id: "self", name: "Studio", status: "active", domains: ["studio.test"], defaultDomain: "studio.test" }] });
    await fill("The name storefront answers at", "shop");
    await click(await forward("Deploy"));
    expect(connection.callsNamed("packageDeploy")[1]).toContain('domains: ["shop.studio.test"]');
  });

  it("asks for a hostname only on a deployable's first deploy, and previews it", async () => {
    const { region } = await analyzed();

    // The report the run parked with is at What it is...
    expect(within(region).getByText("clients/web")).toBeTruthy();
    // ...and the address is asked for, previewed under the cluster's domain
    // at keystroke rate.
    await fill("The name storefront answers at", "shop");
    expect(within(region).getByText("shop.memql.example.com")).toBeTruthy();
  });

  it("refuses a reserved name client-side, exactly as the server would", async () => {
    const { region } = await analyzed();

    await fill("The name storefront answers at", "api");
    expect(within(region).getByText(/"api" is reserved/)).toBeTruthy();
    // Deploy is out of reach while any app has no address the server could take.
    expect(forwardAct("Deploy")).toBeNull();

    await fill("The name storefront answers at", "shop");
    await waitFor(() =>
      expect(forwardAct("Deploy")).toBeTruthy(),
    );
  });

  it("blocks the deploy until it is confirmed, and shows the report first", async () => {
    const { connection } = await analyzed();

    // ANALYZE PARKED THE RUN AND BUILT NOTHING: the gate is always present.
    expect(connection.callsNamed("packageDeploy")).toHaveLength(1);
    expect(connection.callsNamed("packageDeploy")[0]).toContain("confirm: false");

    await fill("The name storefront answers at", "shop");
    await click(await forward("Deploy"));

    const confirmed = connection.callsNamed("packageDeploy")[1] ?? "";
    expect(confirmed).toContain("confirm: true");
    // The hostname the person chose, and the client half defaulted to the
    // cluster's own account (memql#5303, D12).
    expect(confirmed).toContain('placements: {storefront: {accountId: "self", domains: [], hostname: "shop.memql.example.com", target: "candidate"}}');
  });

  it("carries a SKIP all the way to packageDeploy", async () => {
    // THE GAP THAT LET SKIP SHIP BROKEN TWICE. `placementsFrom` and
    // `placementsPayload` were each tested alone and each was right; nothing
    // asserted the wizard's own click produced a call carrying the flag. The
    // engine skips at BUILD and at publish, so a lost flag is minutes of
    // building an app somebody said they did not want, and a site at draft.
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(mintedPackageId(connection), { report: REPORT_TWO }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");

    await fill("The name storefront answers at", "shop");
    await click(within(region).getByRole("radiogroup", { name: "Deploy or skip web" }).querySelectorAll("[role=radio]")[1]);
    await click(await forward("Deploy"));

    const confirmed = connection.callsNamed("packageDeploy").at(-1) ?? "";
    expect(confirmed).toContain("confirm: true");
    expect(confirmed).toContain("skip: true");
    // ...and the skipped app is not given an address it was never asked for,
    // nor the client default the deployed one gets.
    expect(confirmed).toContain('storefront: {accountId: "self", domains: [], hostname: "shop.memql.example.com", target: "candidate"}');
    expect(confirmed).not.toContain('web: {hostname');
    expect(confirmed).not.toContain('web: {accountId');
  });

  it("records a skip as a STANDING choice, not just a fact about this run", async () => {
    // Reported from production: skipping `web` deployed nothing (correct), and
    // then `web` came back on the list as an ordinary "not deployed" row --
    // indistinguishable from one nobody had got to. Clicking it deployed the
    // very app that had just been declined.
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(mintedPackageId(connection), { report: REPORT_TWO }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");

    await fill("The name storefront answers at", "shop");
    await click(within(region).getByRole("radiogroup", { name: "Deploy or skip web" }).querySelectorAll("[role=radio]")[1]);
    await click(await forward("Deploy"));

    const off = connection.callsNamed("disablePackageDeployables").at(-1) ?? "";
    expect(off).toContain('deployableNames: ["web"]');
    // ...and the app that was NOT skipped is not turned off with it.
    expect(off).not.toContain("storefront");
  });

  it("turns nothing off when nothing was skipped", async () => {
    // The negative control: an ordinary deploy must not write an off-list.
    const { connection } = await analyzed();
    await fill("The name storefront answers at", "shop");
    await click(await forward("Deploy"));
    expect(connection.callsNamed("disablePackageDeployables")).toHaveLength(0);
  });

  it("counts only the apps that actually published, not the ones skipped", async () => {
    // Reported from production: skipping one app and deploying said "Published
    // 2 apps. None of them is serving yet."
    //
    // The engine writes a skipped outcome as {name, refusal} with NO hostname
    // key at all, and `listOf<DeployableOutcome>` casts the raw array without
    // normalising -- so `hostname` is `undefined` at runtime while the type
    // says `string`, and `o.hostname !== ""` counts it as published.
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    const pkgId = mintedPackageId(connection);
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(pkgId, { report: REPORT_TWO }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");

    // The run finishes: one app published, one skipped exactly as the engine
    // records it -- no hostname key on the skipped entry.
    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(pkgId, {
        status: "succeeded",
        report: REPORT_TWO,
        finishedAt: "2026-09-01T13:05:00Z",
        deployables: [
          { name: "storefront", siteId: "site-a", hostname: "shop.memql.example.com", bundleRef: "blob://a/v1/", version: "v1", created: true },
          { name: "web", refusal: { code: "deployable_skipped", message: "You chose not to deploy this one.", scope: "web" } },
        ],
      }),
      "NODE_UPDATED",
    );

    const bar = () => document.querySelector(".os-actbar") as HTMLElement;
    // BUILT, in the one vocabulary (2026-09-05, D1/D10): the files are in
    // place and nothing is live, and the bar says exactly that -- one app.
    await waitFor(() => expect((bar().textContent ?? "")).toContain("Built"));
    const said = bar().textContent ?? "";
    expect(said).toContain("in place at shop.memql.example.com, not live yet");
    expect(said).not.toContain("2 apps");
    expect(said).not.toContain("Published");
    expect(said).not.toContain("Deployed");
  });

  it("says Done rather than Cancel once there is nothing left to cancel", async () => {
    // The summary was a Notice in the PANEL with its own Done button, while
    // the bar underneath said the same thing and offered Cancel -- the same
    // state in two places, and the act in the wrong one (DESIGN.md rule 12).
    // Nothing can be cancelled after a deploy has published.
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    const pkgId = mintedPackageId(connection);
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(pkgId, { report: REPORT_TWO }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");
    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(pkgId, {
        status: "succeeded",
        report: REPORT_TWO,
        finishedAt: "2026-09-01T13:05:00Z",
        deployables: [
          { name: "storefront", siteId: "site-a", hostname: "shop.memql.example.com", bundleRef: "blob://a/v1/", version: "v1", created: true },
        ],
      }),
      "NODE_UPDATED",
    );

    const bar = () => document.querySelector(".os-actbar") as HTMLElement;
    await waitFor(() => expect(bar().textContent ?? "").toContain("Built"));
    // GO LIVE IS RIGHT HERE (D10), so the two-step is one screen. The app is
    // an spa, so nothing waits on a readiness answer.
    await waitFor(() => expect([...bar().querySelectorAll("button")].map((b) => (b.textContent ?? "").trim())).toContain("Go live"));
    const buttons = [...bar().querySelectorAll("button")].map((b) => (b.textContent ?? "").trim());
    expect(buttons).toContain("Done");
    expect(buttons).not.toContain("Cancel");
    // ...and the summary is not ALSO in the panel.
    expect(within(region).queryByText(/Go live starts serving/)).toBeNull();

    // Going live flips the app this run put in place, and the bar says so.
    await readTheBar();
    await click(within(bar()).getByRole("button", { name: "Go live" }));
    await waitFor(() =>
      expect(connection.callsNamed("updateSiteStatus")).toEqual(['mutation updateSiteStatus(siteId: "site-a", status: "live")']),
    );
    await waitFor(() => expect((document.querySelector(".os-actbar-word")?.textContent ?? "").trim()).toBe("Live"));
    expect(within(region).getByText("Live at shop.memql.example.com.")).toBeTruthy();
    expect([...bar().querySelectorAll("button")].map((b) => (b.textContent ?? "").trim())).toEqual(["Done"]);
  });

  it("offers no Go live for a placed site the engine will not take live", async () => {
    // Connect Shopify, D5: a storefront placed with no store is refused going
    // live, and the floor asks the engine before offering the act. The app is
    // a STOREFRONT here: only a storefront is asked about.
    const connection = fakeConnection({
      sourceProbe: { "": probeReply() },
      previewReadiness: {
        "site-a": previewReadinessRow({
          siteId: "site-a",
          status: "draft",
          canGoLive: false,
          goLiveRefusal: {
            code: "serving_binding_is_development_store",
            message: "This storefront is bound to a development store.",
            remedy: "Bind a production store on the Store panel.",
          },
        } as never),
      },
    });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    const pkgId = mintedPackageId(connection);
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(pkgId, { report: REPORT_STOREFRONT }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");
    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(pkgId, {
        status: "succeeded",
        report: REPORT_STOREFRONT,
        finishedAt: "2026-09-01T13:05:00Z",
        deployables: [
          { name: "storefront", siteId: "site-a", hostname: "shop.memql.example.com", bundleRef: "blob://a/v1/", version: "v1", created: true },
        ],
      }),
      "NODE_UPDATED",
    );
    const bar = () => document.querySelector(".os-actbar") as HTMLElement;
    await waitFor(() => expect(bar().textContent ?? "").toContain("Built"));
    await waitFor(() => expect(connection.calls.some((c) => c.includes("sitePreviewReadiness") && c.includes("site-a"))).toBe(true));
    expect([...bar().querySelectorAll("button")].map((b) => (b.textContent ?? "").trim())).toEqual(["Done"]);
  });

  it("offers Go live for an spa-only deploy without asking readiness", async () => {
    // Only a storefront can be refused going live, so a run that placed none
    // is not made to wait on a round trip -- and loses nothing when that read
    // fails -- as the deployable page's bar is not (withGoLiveAnswered).
    const connection = fakeConnection({
      sourceProbe: { "": probeReply() },
      previewReadinessError: "readiness is unreachable",
    });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    const pkgId = mintedPackageId(connection);
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(pkgId, { report: REPORT_TWO }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");
    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(pkgId, {
        status: "succeeded",
        report: REPORT_TWO,
        finishedAt: "2026-09-01T13:05:00Z",
        deployables: [
          { name: "web", siteId: "site-web", hostname: "web.memql.example.com", bundleRef: "blob://w/v1/", version: "v1", created: true },
        ],
      }),
      "NODE_UPDATED",
    );
    const bar = () => document.querySelector(".os-actbar") as HTMLElement;
    await waitFor(() => expect([...bar().querySelectorAll("button")].map((b) => (b.textContent ?? "").trim())).toContain("Go live"));
    expect(connection.calls.some((c) => c.includes("sitePreviewReadiness"))).toBe(false);
  });

  it("offers the client to everybody who composes, and their own domain only with the domains part", async () => {
    const { region, view } = await analyzed();
    await openAddresses();
    expect(within(region).getByLabelText("The account storefront is for")).toBeTruthy();
    expect(within(region).getByLabelText("A domain of the client's own for storefront")).toBeTruthy();
    view.unmount();

    // A DEVELOPER DENIED `domains` BY NAME (epic memql#5289): the seeds give
    // developer every part, so the withholding is a grant's, not a rung's.
    const { region: developer } = await analyzed(
      {},
      { role: "developer", capabilities: seededAccessWithout("developer", "app:deployables/domains") },
    );
    await openAddresses();
    expect(within(developer).getByLabelText("The account storefront is for")).toBeTruthy();
    expect(within(developer).queryByLabelText("A domain of the client's own for storefront")).toBeNull();
  });

  it("carries every placement half that was answered, and omits every one that was not", async () => {
    const { connection } = await analyzed();

    await fill("The name storefront answers at", "shop");
    await fill("A domain of the client's own for storefront", "Shop.Acme.COM.");
    await click(await forward("Deploy"));

    const confirmed = connection.callsNamed("packageDeploy")[1] ?? "";
    // The own domain is normalized on the way out. The client half was NOT
    // answered, and that is not an absence: an app nobody tied to a client is
    // the cluster's own (memql#5303, D12), so the placement names `self`.
    expect(confirmed).toContain('domains: ["shop.acme.com"]');
    expect(confirmed).toContain('accountId: "self"');
  });

  it("registers the repository under the default account when analysis starts", async () => {
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    expect(connection.callsNamed("createPackage")).toHaveLength(0);
    await click(await forward("Analyze"));
    expect(connection.callsNamed("packageSourceRegister")).toHaveLength(1);
    expect(connection.callsNamed("packageSourceRegister")[0]).toContain('accountId: "self"');
    expect(connection.callsNamed("packageDeploy")).toHaveLength(1);
  });
});

// ---------------------------------------------------------------------------
// A refused placement half is not a failed deploy
// ---------------------------------------------------------------------------

describe("the compose flow: what the run answers", () => {
  it("renders a refused domain at Where it lives, as a deployable that IS serving", async () => {
    const { connection, region } = await analyzed();

    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(mintedPackageId(connection), {
        status: "succeeded",
        deployables: [
          {
            name: "storefront",
            siteId: "site-shop",
            hostname: "shop.memql.example.com",
            bundleRef: "blob://sites/site-shop/v1/",
            version: "v1",
            created: true,
            domainRefusal: {
              code: "deployable_domain_refused",
              message: "custom_domain_reserved: acme.com is this cluster's own domain",
              scope: "storefront",
              fatal: false,
            },
          },
        ],
        finishedAt: "2026-09-01T13:05:00Z",
      }),
    );

    // The headline says it is LIVE. The guard's own sentence is beneath it.
    expect(
      await within(region).findByText("It is live at its cluster address, but the domain was not bound"),
    ).toBeTruthy();
    expect(within(region).getByText("custom_domain_reserved: acme.com is this cluster's own domain")).toBeTruthy();
    expect(within(region).getByText("Built. In place at shop.memql.example.com", { exact: false })).toBeTruthy();
  });

  it("renders a refused CLIENT tie the same way, and says the deployable is live", async () => {
    const { connection, region } = await analyzed();

    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(mintedPackageId(connection), {
        status: "succeeded",
        deployables: [
          {
            name: "storefront",
            siteId: "site-shop",
            hostname: "shop.memql.example.com",
            bundleRef: "blob://sites/site-shop/v1/",
            version: "v1",
            created: true,
            accountRefusal: {
              code: "deployable_account_refused",
              message: "account_not_found: no client with that id is one you can read",
              scope: "storefront",
              fatal: false,
            },
          },
        ],
        finishedAt: "2026-09-01T13:05:00Z",
      }),
    );

    expect(await within(region).findByText("It is live, but not tied to that client")).toBeTruthy();
    expect(within(region).getByText("account_not_found: no client with that id is one you can read")).toBeTruthy();
  });

  it("stops the rail where a refused run stopped, in the server's own words", async () => {
    const connection = fakeConnection({ sourceProbe: { "": probeReply() } });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));

    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(mintedPackageId(connection), {
        status: "refused",
        report: null,
        error: { code: "package_manifest_missing", message: "no memql-package.yaml at the root of acme/storefront" },
      }),
      "NODE_CREATED",
    );

    expect(await within(region).findByText("no memql-package.yaml at the root of acme/storefront")).toBeTruthy();
    // With no report, analysis stops on Configuration. Review has nothing to
    // show yet, and stays ahead along with the remaining steps.
    expect(railStates(region)).toEqual(["complete", "complete", "complete", "complete", "stopped", "ahead", "ahead", "ahead", "ahead"]);
    // ...and the one forward act is Retry, on the bar beside Cancel -- so
    // leaving a stopped flow is as reachable as trying it again.
    expect(forwardAct("Retry")).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// Closing and reopening
// ---------------------------------------------------------------------------

describe("the compose flow: leaving and coming back", () => {
  it("lands on the same rail, with the report in place", async () => {
        // A window that was closed mid-compose: the run is parked, and the list's
    // "will serve" row is how somebody finds it again.
    mount(fakeConnection({ packages: [ACME], awaitingConfirm: [parkedRun("pkg-acme")], sites: [] }), { section: "sources" });
    await openSourcePage("acme");
    await click(within(document.querySelector(".os-actbar") as HTMLElement).getByRole("button", { name: "Review" }));

    // THE TITLE NAMES THE SOURCE. Reopening a gate for a source added days ago
    // is not adding a new deployable, and calling it one is what made the
    // whole-manifest report beside it read as the source being added again.
    const region = await screen.findByRole("region", { name: "Deploy acme" });
    expect(within(region).getByText("acme/storefront at main")).toBeTruthy();
    expect(within(region).getByText("clients/web")).toBeTruthy();
    expect(railStates(region)).toEqual(["complete", "complete", "complete", "open", "skipped", "pending"]);
    await openAddresses();
    expect(await forward("Deploy")).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// A gate with no address left to ask for
// ---------------------------------------------------------------------------

describe("a gate over apps that already have their addresses", () => {
  // THE UPDATE THAT WAITS FOR A PERSON. An automatic run parks when its plan
  // changes, and a Redeploy can be left at the gate, and either way every app
  // the run would publish already has a site. The row used to open this flow
  // on an Address step with no question on it and no Deploy on the bar, so the
  // run could only be cancelled from here.
  const site = (status: string) =>
    siteRow({ id: "site-store", hostname: "shop.memql.example.com", status, packageId: "pkg-acme", packageDeployableName: "storefront" });

  async function openGate(connection: FakeConnection): Promise<HTMLElement> {
    mount(connection);
    await click((await screen.findByText("storefront")).closest(".os-row") as HTMLElement);
    return screen.findByRole("region", { name: /^Deploy / });
  }

  const finished = (over: Record<string, unknown> = {}) =>
    parkedRun("pkg-acme", {
      status: "succeeded",
      finishedAt: "2026-09-01T13:05:00Z",
      deployables: [{ name: "storefront", siteId: "site-store", hostname: "shop.memql.example.com", bundleRef: "blob://a/v2/", version: "v2", created: false }],
      ...over,
    });

  it("offers Deploy at Review, and the rail says where the app stays", async () => {
    const run = parkedRun("pkg-acme");
    const region = await openGate(fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("live")] }));
    expect(await forward("Deploy")).toBeTruthy();
    expect(forwardAct("Choose addresses")).toBeNull();
    expect(railStates(region)).toEqual(["complete", "complete", "complete", "complete", "skipped", "pending"]);
    expect(within(region).getByText("shop.memql.example.com")).toBeTruthy();
    expect((document.querySelector(".os-actbar") as HTMLElement).textContent ?? "").toContain("visitors get this version as soon as it is deployed");
  });

  it("confirms the run that asked, sending no address and no domains", async () => {
    const run = parkedRun("pkg-acme");
    const connection = fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("live")] });
    await openGate(connection);
    const deploy = await forward("Deploy");
    await readTheBar();
    await click(deploy);
    const confirm = connection.callsNamed("packageDeploy").find((c) => c.includes("confirm: true")) ?? "";
    expect(confirm).toContain('placements: {storefront: {target: "candidate"}}');
    expect(confirm).toContain('deploymentId: "dep-1"');
  });

  it("shows the address read-only when the step is opened, with Deploy still on the bar", async () => {
    const run = parkedRun("pkg-acme");
    const region = await openGate(fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("live")] }));
    await forward("Deploy");
    await click(within(region).getByRole("button", { name: /^Address/ }));
    expect(within(region).getByLabelText("Where storefront lives").textContent).toContain("shop.memql.example.com");
    expect(screen.queryByLabelText("The name storefront answers at")).toBeNull();
    expect(forwardAct("Deploy")).toBeTruthy();
  });

  it("keeps a run scoped to one app scoped, without an empty domains list", async () => {
    // `domains: []` is a value the engine reads: it opts this run out of the
    // domains the manifest declares. An app nobody was asked about sends none.
    const run = parkedRun("pkg-acme", { report: REPORT_TWO, scopedTo: ["storefront"] });
    const connection = fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("live")] });
    await openGate(connection);
    const deploy = await forward("Deploy");
    await readTheBar();
    await click(deploy);
    const confirm = connection.callsNamed("packageDeploy").find((c) => c.includes("confirm: true")) ?? "";
    expect(confirm).toContain('storefront: {target: "candidate"}');
    expect(confirm).toMatch(/web: \{[^}]*skip: true\}/);
    expect(confirm).toContain('deploymentId: "dep-1"');
  });

  it("ends on Live for a site that was already serving, with no Go live to press", async () => {
    const run = parkedRun("pkg-acme");
    const connection = fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("live")] });
    await openGate(connection);
    await forward("Deploy");
    await emit(connection, DEPLOYMENT_CONCEPT, finished(), "NODE_UPDATED");
    const bar = () => document.querySelector(".os-actbar") as HTMLElement;
    await waitFor(() => expect(bar().textContent ?? "").toContain("serving at shop.memql.example.com"));
    expect(bar().textContent ?? "").toContain("Live");
    expect([...bar().querySelectorAll("button")].map((b) => (b.textContent ?? "").trim())).toEqual(["Done"]);
  });

  it("still ends on Go live for a site that has never served", async () => {
    const run = parkedRun("pkg-acme");
    const connection = fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("draft")] });
    await openGate(connection);
    await forward("Deploy");
    expect((document.querySelector(".os-actbar") as HTMLElement).textContent ?? "").toContain("going live is the step after");
    await emit(connection, DEPLOYMENT_CONCEPT, finished(), "NODE_UPDATED");
    expect(await forward("Go live")).toBeTruthy();
    expect((document.querySelector(".os-actbar") as HTMLElement).textContent ?? "").toContain("not live yet");
  });

  it("still asks where a new app lives when its sibling already serves", async () => {
    const run = parkedRun("pkg-acme", { report: REPORT_TWO });
    const region = await openGate(fakeConnection({ packages: [ACME], awaitingConfirm: [run], deployments: { "pkg-acme": [run] }, sites: [site("live")] }));
    expect(await forward("Choose addresses")).toBeTruthy();
    expect(forwardAct("Deploy")).toBeNull();
    expect(railStates(region)[3]).toBe("open");
  });
});

// ---------------------------------------------------------------------------
// What the compose surface does not do
// ---------------------------------------------------------------------------

describe("what the compose flow does not do", () => {
  it("requires GitHub setup by a cluster owner without offering token creation", async () => {
    const connection = fakeConnection({ credentials: [], githubApp: { configured: false, canSetup: true } });
    const { region } = await compose(connection);
    await chooseSource(region, /A repository/);
    expect(await within(region).findByRole("img", { name: "GitHub setup needed" })).toBeTruthy();
    expect(forwardAct("Connect GitHub")).toBeNull();
    expect(forwardAct("Analyze")).toBeNull();
    expect(within(region).queryByRole("radio", { name: "A token" })).toBeNull();
    expect(within(region).queryByLabelText("The github.com access token")).toBeNull();
    expect(connection.callsNamed("sourceCredentialCreate")).toHaveLength(0);
    expect(connection.callsNamed("createPackage")).toHaveLength(0);
  });

  it("asks a cluster owner to set up GitHub when the composer cannot", async () => {
    const connection = fakeConnection({ credentials: [], githubApp: { configured: false, canSetup: false } });
    const { region } = await compose(connection, { role: "developer" });
    await chooseSource(region, /A repository/);
    expect(await within(region).findByRole("img", { name: "GitHub setup needed" })).toBeTruthy();
    expect(forwardAct("Set up GitHub")).toBeNull();
    expect(forwardAct("Connect GitHub")).toBeNull();
    expect(forwardAct("Analyze")).toBeNull();
    expect(within(region).queryByRole("radio", { name: "A token" })).toBeNull();
    expect(within(region).queryByLabelText("The github.com access token")).toBeNull();
    expect(connection.callsNamed("sourceCredentialCreate")).toHaveLength(0);
    expect(connection.callsNamed("createPackage")).toHaveLength(0);
  });

  it("offers GitHub connection without a pasted-token creation route", async () => {
    const connection = fakeConnection({ credentials: [] });
    const { region } = await compose(connection);
    await chooseSource(region, /A repository/);
    expect(document.querySelector("[data-toast], .os-toast, dialog, [role='dialog']")).toBeNull();
    expect(await within(region).findByRole("img", { name: "GitHub setup needed" })).toBeTruthy();
    expect(within(region).queryByRole("radio", { name: "A token" })).toBeNull();
    expect(within(region).queryByLabelText(URL_FIELD)).toBeNull();
    expect(within(region).queryByLabelText("The github.com access token")).toBeNull();
    expect(connection.callsNamed("sourceCredentialCreate")).toHaveLength(0);
  });

  it("reads no zip Library until the zip branch is showing", async () => {
    const connection = fakeConnection({ artifacts: [ZIP] });
    const { region } = await compose(connection);
    expect(connection.callsNamed("libraryArtifacts")).toHaveLength(0);

    await chooseSource(region, /A zip in Files/);
    await waitFor(() => expect(connection.callsNamed("libraryArtifacts")).toHaveLength(1));
  });
});

// ---------------------------------------------------------------------------
// A private repository, end to end
// ---------------------------------------------------------------------------

describe("a private repository whose build output is committed", () => {
  it("goes Add a deployable -> published using its GitHub account without a token form", async () => {
    const connection = fakeConnection({
      sourceProbe: { "cred-acme": probeReply({ private: true, defaultBranch: "main" }) },
      repositories: repositoriesReply({ repositories: [repositoryFixture({ fullName: "acme/storefront", private: true })] }),
    });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await within(region).findByText(/private, and reachable under this credential/);
    expect(within(region).queryByLabelText("The github.com access token")).toBeNull();

    // Analyze.
    await fill(NAME_FIELD, "acme");
    await click(await forward("Analyze"));
    expect(connection.callsNamed("packageSourceRegister")[0]).toContain('credentialId: "cred-acme"');
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(mintedPackageId(connection)), "NODE_CREATED");
    await within(region).findByText("clients/web");

    // Where it lives, then Deploy.
    await fill("The name storefront answers at", "shop");
    await click(await forward("Deploy"));

    await emit(
      connection,
      DEPLOYMENT_CONCEPT,
      parkedRun(mintedPackageId(connection), {
        status: "succeeded",
        deployables: [
          {
            name: "storefront",
            siteId: "site-shop",
            hostname: "shop.memql.example.com",
            bundleRef: "blob://sites/site-shop/v1/",
            version: "v1",
            created: true,
          },
        ],
        finishedAt: "2026-09-01T13:05:00Z",
      }),
    );

    // THE OUTCOME IS THE BAR'S NOW, not a notice in the panel: it used to be
    // said in both places, and the act sat on the notice while the bar offered
    // Cancel (DESIGN.md rule 12).
    await waitFor(() =>
      expect((document.querySelector(".os-actbar")?.textContent ?? "")).toContain("in place at shop.memql.example.com"),
    );
    expect(railStates(region)).toEqual(["complete", "complete", "complete", "complete", "complete", "complete", "complete", "skipped", "open"]);
    // The addresses are facts now, and the one that landed is the run's own.
    expect(within(region).queryByLabelText("The name storefront answers at")).toBeNull();
    expect(within(region).getAllByText("shop.memql.example.com").length).toBeGreaterThan(0);

    expect(connection.callsNamed("sourceCredentialCreate")).toHaveLength(0);
    expect(connection.callsNamed("sourceRepositories")).toContain('builtin sourceRepositories(credentialId: "cred-acme", page: 1, connectionId: "source-cred-acme-i-acme")');
  });
});

// ---------------------------------------------------------------------------
// A GATE FOR ONE APP IS ABOUT ONE APP
// ---------------------------------------------------------------------------
//
// Reported with a screenshot: deploying the `web` app that had been skipped
// opened a page titled "Add a deployable" whose What-it-is read "2 apps, 1 MemQL
// domain" and listed `storefront` beside `web`. The source had been added days
// earlier and storefront was serving; the page read as though the whole source
// were being added again.
//
// The analysis reads the whole tree, so its report names every app the
// manifest declares. That is right for a whole-source deploy and wrong here.
describe("a gate opened for one app", () => {
  it("names that app and lists it alone, not every app in the manifest", async () => {
    // The real chain: a source declaring two apps, one of them never
    // deployed. Clicking it opens the flow for THAT app (a click never acts,
    // 2026-09-05 D6), and Analyze runs the analysis that parks its gate.
    const connection = fakeConnection({
      packages: [{ ...ACME, declares: [{ name: "storefront", kind: "spa" }, { name: "web", kind: "spa" }] }],
      sites: [],
    });
    mount(connection, { section: "sources" });
    const page = await openSourcePage("acme");
    await click((await within(page).findByText("web")).closest("button"));

    // NAMED FROM THE CLICK. Both facts are known before anything runs -- the
    // app from the row, the source from the row's package. Composing the
    // title from the RUN is what called this "Add a deployable" for as long as
    // the analysis took.
    expect(await screen.findByRole("region", { name: "Deploy web from acme" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Add a deployable" })).toBeNull();
    expect(connection.callsNamed("packageDeploy")).toHaveLength(0);

    await click(await forward("Analyze"));
    await waitFor(() => expect(connection.callsNamed("packageDeploy").length).toBeGreaterThan(0));
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun("pkg-acme", { report: REPORT_TWO }), "NODE_CREATED");

    const region = await screen.findByRole("region", { name: "Deploy web from acme" });
    // What it is lists the ONE app the gate is about. `storefront` is in the
    // same manifest and is not what anybody is being asked about.
    expect(within(region).getByText("clients/marketing")).toBeTruthy();
    expect(within(region).queryByText("clients/web")).toBeNull();
    // ...AND SO DOES WHERE IT LIVES (D6). The scope used to reach the wire and
    // never the form: with neither app placed, the stop asked about
    // `storefront` too, with a Deploy/Skip pill on each, and the bar counted
    // "2 of 2 apps".
    await openAddresses();
    expect(within(region).getByLabelText("The name web answers at")).toBeTruthy();
    expect(within(region).queryByLabelText("The name storefront answers at")).toBeNull();
    expect(within(region).queryByRole("radiogroup", { name: /Deploy or skip/ })).toBeNull();
    expect(document.querySelector(".os-actbar")?.textContent ?? "").not.toContain("of 2 apps");
  });

  it("is scoped ON THE WIRE, and stays scoped through a retry", () => {
    // The display is downstream of this. The engine derives `scopedTo` from
    // the placements' SKIPS, so an unscoped call parks a gate about the whole
    // source -- read by every sibling as its own, and rebuilding all of them
    // when confirmed.
    const declared = [{ name: "storefront" }, { name: "web" }];
    expect(everyOtherAppSkipped(declared, "web")).toEqual({
      storefront: { hostname: "", accountId: "", ownDomain: "", skip: true },
    });
    // Scope is the COMPLEMENT of the skips: the app being deployed is absent.
    expect(everyOtherAppSkipped(declared, "web").web).toBeUndefined();
    // A source with one app scoped to it skips nothing, which the engine
    // reads as the whole source -- correct, and the same statement.
    expect(everyOtherAppSkipped([{ name: "web" }], "web")).toEqual({});
  });
});

// ---------------------------------------------------------------------------
// THE ADDRESS IS CHECKED WHILE IT IS TYPED (2026-09-05, D7)
// ---------------------------------------------------------------------------

describe("the address, checked as it is typed", () => {
  it("starts as a GENERATED name that the cluster has checked, not the app's own", async () => {
    const { region } = await analyzed();
    await openAddresses();
    const field = within(region).getByLabelText("The name storefront answers at") as HTMLInputElement;
    // Two ordinary words, never `storefront`: every source declares that
    // name, so the first person on a cluster took it and the second found it
    // taken at the end of the flow.
    expect(field.value).toMatch(/^[a-z]+-[a-z]+$/);
    expect(field.value).not.toBe("storefront");
    // ...and the cluster was asked about it before anybody typed anything.
    await waitFor(() => expect(verdict(region)).toContain("free"));
    expect(await forward("Deploy")).toBeTruthy();
  });

  it("says a taken name is taken, in the cluster's words, and holds Deploy back", async () => {
    const { region } = await analyzed({ takenHostnames: ["shop.memql.example.com"] });
    await fill("The name storefront answers at", "shop");
    // While the question is out, the line says so rather than nothing.
    await waitFor(() => expect(verdict(region)).toMatch(/checking|already taken/));
    await waitFor(() => expect(verdict(region)).toContain("shop.memql.example.com is already taken"));
    expect(forwardAct("Deploy")).toBeNull();
    // A free name, and Deploy comes back.
    await fill("The name storefront answers at", "shop-two");
    await waitFor(() => expect(verdict(region)).toContain("shop-two.memql.example.com -- free"));
    expect(await forward("Deploy")).toBeTruthy();
  });

  it("asks the cluster about a client's own domain too", async () => {
    const { region, connection } = await analyzed({ takenHostnames: ["www.acme.com"] });
    await fill("The name storefront answers at", "shop");
    await fill("A domain of the client's own for storefront", "www.acme.com");
    await waitFor(() => expect(connection.callsNamed("customDomainCheck").length).toBeGreaterThan(0));
    await waitFor(() => expect(verdict(region)).toContain("www.acme.com is already taken"));
    expect(forwardAct("Deploy")).toBeNull();
  });

  it("Generate draws again until the cluster says a name is free", async () => {
    // The fake calls every name free, so one draw lands -- and the draw that
    // lands was checked, which is the assertion: the field never shows a
    // generated name the person cannot have.
    const { region, connection } = await analyzed();
    await openAddresses();
    const before = connection.callsNamed("siteHostnameCheck").length;
    await click(within(region).getByRole("button", { name: "Generate an address for storefront" }));
    await waitFor(() => expect(connection.callsNamed("siteHostnameCheck").length).toBeGreaterThan(before));
    await openAddresses();
    const field = within(region).getByLabelText("The name storefront answers at") as HTMLInputElement;
    await waitFor(() => expect(field.value).toMatch(/^[a-z]+-[a-z]+$/));
    await waitFor(() => expect(verdict(region)).toContain(`${field.value}.memql.example.com -- free`));
  });
});

// ---------------------------------------------------------------------------
// ONE SOURCE, ONCE (2026-09-05, D8)
// ---------------------------------------------------------------------------

describe("a source this cluster already tracks", () => {
  it("allows the same repository under a distinct credential and ownership tuple", async () => {
    const connection = fakeConnection({
      packages: [ACME], sourceProbe: { "": probeReply({ defaultBranch: "main" }) },
      repositories: repositoriesReply({ repositories: [repositoryFixture({ fullName: "ACME/storefront", url: "https://github.com/ACME/storefront.git" })] }),
    });
    const { region } = await compose(connection);
    await chooseRepository(region);
    // The same repository under a different spelling, at the default branch
    // ACME tracks by name -- which the probe's answer is what lets the stop
    // read as one ref.
    await fill(NAME_FIELD, "acme again");
    expect(within(region).queryByText(/already tracked by/)).toBeNull();
    expect(await forward("Analyze")).toBeTruthy();
    expect(connection.callsNamed("createPackage")).toHaveLength(0);
  });

  it("does not count an ARCHIVED source, which is how a source is added again", async () => {
    const connection = fakeConnection({
      packages: [{ ...ACME, status: "archived" }],
      sourceProbe: { "": probeReply({ defaultBranch: "main" }) },
    });
    const { region } = await compose(connection);
    await chooseRepository(region);
    await within(region).findByText(/public, default branch main/);
    await fill(NAME_FIELD, "acme again");
    expect(within(region).queryByText(/already tracked by/)).toBeNull();
    expect(await forward("Analyze")).toBeTruthy();
    expect(connection.callsNamed("createPackage")).toHaveLength(0);
  });
});


describe("composition write failures and bindings", () => {
  it("keeps activation available when enabling the app is refused, without starting analysis", async () => {
    const connection = fakeConnection({ packages: [{...ACME, declares:[{name:"storefront",kind:"spa"}], disabledDeployables:["storefront"]}], enableDeployablesError:"Activation was refused" });
    mount(connection, { section: "sources" });
    const page = await openSourcePage("acme");
    await click((await within(page).findByText("storefront")).closest("button"));
    await click(await forward("Activate"));
    expect(await screen.findByText("Activation was refused")).toBeTruthy();
    expect(forwardAct("Activate")).toBeTruthy();
    expect(connection.callsNamed("packageDeploy")).toHaveLength(0);
  });

  it("does not confirm a deploy when recording its skipped apps is refused", async () => {
    const { connection, region } = await analyzed({disableDeployablesError:"Skip was refused"});
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(mintedPackageId(connection), { report: REPORT_TWO }));
    await fill("The name storefront answers at", "shop");
    await click(within(region).getByRole("radiogroup", {name:"Deploy or skip web"}).querySelectorAll("[role=radio]")[1]);
    await click(await forward("Deploy"));
    expect(await screen.findByText("Skip was refused")).toBeTruthy();
    expect(connection.callsNamed("packageDeploy").some(c=>c.includes("confirm: true"))).toBe(false);
  });

  it("keeps a partial Go live honest and retries only the remaining apps", async () => {
    const errors: Record<string,string> = {"site-web":"Serving was refused"};
    const {connection} = await analyzed({siteStatusErrors:errors});
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(mintedPackageId(connection), {status:"succeeded", report:REPORT_TWO, deployables:[
      {name:"storefront",siteId:"site-shop",hostname:"shop.memql.example.com",bundleRef:"blob://sites/site-shop/v1/",created:true},
      {name:"web",siteId:"site-web",hostname:"web.memql.example.com",bundleRef:"blob://sites/site-web/v1/",created:true}
    ]}));
    await click(await forward("Go live"));
    expect(await screen.findByText("Serving was refused")).toBeTruthy();
    expect(screen.getByText("1 app is live.")).toBeTruthy();
    expect(document.querySelector(".os-actbar-word")?.textContent).toBe("Built");
    delete errors["site-web"];
    await click(await forward("Go live"));
    await waitFor(()=>expect(document.querySelector(".os-actbar-word")?.textContent).toBe("Live"));
    expect(connection.callsNamed("updateSiteStatus").filter(c=>c.includes('siteId: "site-shop"'))).toHaveLength(1);
    expect(connection.callsNamed("updateSiteStatus").filter(c=>c.includes('siteId: "site-web"'))).toHaveLength(2);
  });

  it("carries a Shopify binding through CI destination creation", async () => {
    const connection=fakeConnection();
    const {region}=await compose(connection);
    await chooseSource(region,/Pushed by your CI/);
    await fill(NAME_FIELD,"Storefront");
    await choose("What kind of deployable this is","Shopify storefront");
    // A STOREFRONT MAY BE CREATED UNBOUND (epic memql#5530). Registering a
    // store needs a cluster owner and three cluster secrets; blocking the add
    // on that would stop somebody who can create deployables from creating a
    // storefront at all. So the forward act is reachable with no store
    // chosen -- which it was NOT before this epic, when two free-text fields
    // were required and were written onto the site row as a second record of
    // a store the cluster already had.
    await fill("The name Storefront answers at","storefront");
    await click(await forward("Analyze"));
    const create=connection.callsNamed("createSite")[0] ?? "";
    expect(create).toContain('kind: "shopify_storefront"');
    expect(create).not.toContain("storeDomain");
    expect(create).not.toContain("storefrontTokenRef");
  });

  it("names the store a storefront fronts, and never copies it",async()=>{
    const connection=fakeConnection({stores:[STORE]});
    const {region}=await compose(connection);
    await chooseSource(region,/Pushed by your CI/);
    await fill(NAME_FIELD,"Storefront");
    await choose("What kind of deployable this is","Shopify storefront");
    await choose("The Shopify store this storefront fronts","example.myshopify.com");
    await fill("The name Storefront answers at","storefront");
    await click(await forward("Analyze"));
    const create=connection.callsNamed("createSite")[0] ?? "";
    // THE ROW ID, and nothing about the store beyond it. The domain and the
    // Storefront token reference live on the store row and the edge resolves
    // both through it, so a copy here would be the duplication this epic
    // removed, re-created by the surface that creates deployables.
    expect(create).toContain('storeId: "store-example"');
    expect(create).not.toContain("myshopify.com");
  });
});


describe("discarding an unplaced setup", () => {
  function setup(over: Partial<ComposePageProps> = {}, archiveError?: string) {
    const connection = fakeConnection({ archiveError });
    h.connection = connection;
    const pkg = packageFromRow({ ...ACME, sourceKind: "zip", repoUrl: "" } as Row);
    const run = deploymentFromRow(parkedRun(pkg.id, { status: "refused", error: {code: "package_manifest_invalid", message: "external assets require a repository source"} }));
    const onBack = vi.fn();
    render(withSession(<ComposePage clusterDomain="memql.test" can={ALL_PARTS} isClusterOwner viewerUserId="u-me" credentials={[]}
      source={pkg} parked={{pkg, run}} siteFeed={{state: "live", error: ""}} placedSources={[]} onBack={onBack} {...over} />, { role: "owner", userId: "u-me" }));
    return {connection, onBack};
  }
  it("discards a refused ZIP setup only after confirming its source name", async () => {
    const {connection, onBack} = setup();
    await click(await screen.findByRole("button", { name: "Discard" }));
    expect(connection.callsNamed("packageArchive")).toHaveLength(0);
    await fill("Type acme to confirm", "acme");
    await readTheBar();
    await click(screen.getByRole("button", {name: "Discard"}));
    await waitFor(() => expect(onBack).toHaveBeenCalledOnce());
    expect(connection.callsNamed("packageArchive")[0]).toContain('packageId: "pkg-acme"');
    expect(connection.callsNamed("packageArchive")[0]).toContain('confirmName: "acme"');
  });
  it("keeps the setup reachable if the cluster refuses to discard it", async () => {
    const {onBack} = setup({}, "archive_failed: Cannot archive this source");
    await click(await screen.findByRole("button", {name: "Discard"}));
    await fill("Type acme to confirm", "acme");
    await readTheBar();
    await click(screen.getByRole("button", {name: "Discard"}));
    expect(await screen.findByText("Cannot archive this source")).toBeTruthy();
    expect(onBack).not.toHaveBeenCalled();
  });
  it("does not offer to discard a whole source with an existing site", async () => {
    setup({ placedSources: [{packageId: "pkg-acme", name: "web", siteId: "existing"}] });
    expect(await screen.findByRole("button", {name: "Retry"})).toBeTruthy();
    expect(screen.queryByRole("button", {name: "Discard"})).toBeNull();
  });
  it("does not offer discard while the site list is loading", async () => {
    setup({siteFeed: {state: "seeding", error: ""}});
    expect(await screen.findByRole("button", {name: "Retry"})).toBeTruthy();
    expect(screen.queryByRole("button", {name: "Discard"})).toBeNull();
  });
  it("deactivates only the selected unplaced app even when its sibling has a site", async () => {
    const {connection, onBack} = setup({only: "storefront", placedSources: [{packageId: "pkg-acme", name: "web", siteId: "existing"}]});
    await click(await screen.findByRole("button", {name: "Deactivate"}));
    await fill("Type storefront to confirm", "storefront");
    await readTheBar();
    await click(screen.getByRole("button", {name: "Deactivate"}));
    await waitFor(() => expect(onBack).toHaveBeenCalledOnce());
    expect(connection.callsNamed("packageArchive")).toHaveLength(0);
    expect(connection.callsNamed("packageDeactivateDeployable")[0]).toContain('deployableName: "storefront"');
  });
});


describe("installing package DSL without publishing websites", () => {
  const websites = ["memql-website", "znas-website"];
  const report = { ...REPORT_TWO, dslChanges: true,
    dslDomains: [{ domain: "znasdelivery", files: 3, constructs: { automation: 12 } }],
    deployables: REPORT_TWO.deployables.map((app, index) => ({ ...app, name: websites[index]!, deployment: { slug: websites[index], domains: [index === 0 ? "platform.example" : "company.example"] } })),
  };
  it("reads the confirmed installation after connection replacement without claiming another analysis or repeating the write", async () => {
    const connection = fakeConnection();
    h.connection = connection;
    const pkg = packageFromRow(ACME);
    const page = () => withSession(<ComposePage clusterDomain="memql.test" can={ALL_PARTS} isClusterOwner viewerUserId="u-me" credentials={[]}
      source={pkg} siteFeed={{ state: "live", error: "" }} placedSources={[]} onBack={vi.fn()} />, { role: "owner", userId: "u-me" });
    const view = render(page());
    await click(await forward("Analyze"));
    const dslReport = { ...report, deployables: [] };
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(pkg.id, { report: dslReport }), "NODE_CREATED");
    await click(await forward("Review installation"));
    await click(await forward("Install MemQL changes"));
    await waitFor(() => expect(connection.callsNamed("packageDeploy")).toHaveLength(2));
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(pkg.id, { status: "staging_dsl", report: dslReport }), "NODE_UPDATED");

    // A replacement connection has no timeline until its fresh read returns.
    // The known request remains selected, but its operation state is unknown.
    const deployments: Record<string, Row[]> = {};
    const recovered = fakeConnection({ deployments });
    h.connection = recovered;
    view.rerender(page());
    await waitFor(() => expect(document.querySelector(".os-actbar-word")?.textContent).toBe("Checking status"));
    expect(document.querySelector(".os-actbar")?.textContent).not.toMatch(/Analyzing|Downloading and checking/);
    expect(screen.queryByText("Waiting for the analysis report.")).toBeNull();
    expect(forwardAct("Install MemQL changes")).toBeNull();

    deployments[pkg.id] = [parkedRun(pkg.id, { status: "succeeded", report: dslReport, dslVersion: "packages/delivery/content/" })];
    await click(screen.getByRole("button", { name: "Read status again" }));
    await waitFor(() => expect(document.querySelector(".os-actbar-word")?.textContent).toBe("MemQL changes staged"));
    expect(screen.queryByRole("button", { name: "Read status again" })).toBeNull();
    expect(connection.callsNamed("packageDeploy")).toHaveLength(2);
    expect(recovered.callsNamed("packageDeploy")).toHaveLength(0);
  });
  it("keeps an archived source's current state ahead of its historical staging receipt", async () => {
    const connection = fakeConnection();
    h.connection = connection;
    const pkg = packageFromRow({ ...ACME, status: "archived" } as Row);
    const run = deploymentFromRow(parkedRun(pkg.id, { status: "succeeded", report: { ...report, deployables: [] }, dslVersion: "packages/delivery/content/" }));
    render(withSession(<ComposePage clusterDomain="memql.test" can={ALL_PARTS} isClusterOwner viewerUserId="u-me" credentials={[]}
      source={pkg} parked={{ pkg, run }} siteFeed={{ state: "live", error: "" }} placedSources={[]} onBack={vi.fn()} />, { role: "owner", userId: "u-me" }));
    await waitFor(() => expect(document.querySelector(".os-actbar-word")?.textContent).toBe("Archived"));
    expect(document.querySelector(".os-actbar")?.textContent).toContain("restore the source");
  });
  async function uploadedReport(over: Record<string, unknown> = {}) {
    const connection = fakeConnection({ artifacts: [ZIP], artifactProbe: { "artifact-zip": zipReply({ isPackage: true }) } });
    const { region } = await compose(connection);
    await chooseSource(region, /A zip in Files/);
    await click(await within(region).findByText("storefront-build.zip"));
    await fill(NAME_FIELD, "znas");
    await click(await forward("Analyze"));
    const packageId = mintedPackageId(connection);
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(packageId, { report: { ...report, ...over } }), "NODE_CREATED");
    await within(region).findByText("clients/marketing");
    await openAddresses();
    for (const website of websites) await click(within(region).getByRole("radiogroup", { name: `Deploy or skip ${website}` }).querySelectorAll("[role=radio]")[1]);
    return { connection, region, packageId };
  }
  it("confirms the analyzed snapshot with both websites explicitly skipped and no production placement", async () => {
    const { connection, region, packageId } = await uploadedReport();
    expect(within(region).getByText(/No website will be built or published/)).toBeTruthy();
    expect(connection.callsNamed("packageDeploy")).toHaveLength(1);
    await click(await forward("Install MemQL changes"));
    const confirmed = connection.callsNamed("packageDeploy").at(-1) ?? "";
    expect(confirmed).toContain('confirm: true');
    expect(confirmed).toContain('deploymentId: "dep-1"');
    for (const website of websites) expect(confirmed).toContain(`"${website}": {domains: [], skip: true}`);
    expect(confirmed).not.toMatch(/hostname|accountId|memql\.io|znas\.io|target: "candidate"/);
    expect(connection.callsNamed("sitePublishFromArtifact")).toHaveLength(0);
    await emit(connection, DEPLOYMENT_CONCEPT, parkedRun(packageId, { status: "succeeded", report, dslVersion: "packages/znasdelivery/content-hash/", deployables: websites.map(name => ({ name, refusal: { code: "deployable_skipped", message: "Skipped" } })) }), "NODE_UPDATED");
    await waitFor(() => expect(document.querySelector(".os-actbar")?.textContent).toContain("MemQL changes staged"));
    expect(document.querySelector(".os-actbar")?.textContent).not.toContain("restarts were requested");
    expect(within(region).getByRole("button", { name: /Result MemQL changes staged/ })).toBeTruthy();
    expect(within(region).queryByRole("button", { name: /Live Open to visitors/ })).toBeNull();
    expect(forwardAct("Go live")).toBeNull();
  });
  it.each([
    ["no DSL", { dslDomains: [], dslChanges: true }],
    ["unchanged DSL", { dslChanges: false }],
    ["unknown DSL change", { dslChanges: undefined }],
  ])("does not confirm all skipped websites with %s", async (_name, over) => {
    const { connection } = await uploadedReport(over);
    expect(forwardAct("Install MemQL changes")).toBeNull();
    expect(forwardAct("Deploy")).toBeNull();
    expect(connection.callsNamed("packageDeploy")).toHaveLength(1);
  });
});
