import { describe, expect, it } from "vitest";

import {
  EMPTY_ADDRESS,
  EMPTY_DRAFT,
  addressChecked,
  addressReady,
  appsToPlace,
  duplicateSource,
  dslOnlySelectionReady,
  everyAppPlaced,
  movingStopFor,
  normalizeRepoSource,
  pathOf,
  phaseOf,
  placementsComplete,
  placementsFrom,
  runForScopedFlow,
  seedAddress,
  sourceReady,
  suggestName,
  type AddressDraft,
  type AddressVerdicts,
  type ComposeDraft,
} from "../../src/apps/deployables/page/compose";
import { NICKNAME_WORDS } from "../../src/apps/deployables/packages/nickname";
import type { AnalysisReport, DeploymentRow, PackageRow } from "../../src/apps/deployables/packages/rows";
import { placementsPayload } from "../../src/apps/deployables/packages/calls";
import {
  EMPTY_MANIFEST,
  PROBE_REASON_CODES,
  branchNamesFrom,
  manifestFrom,
  manifestIsEmpty,
  probeNote,
  probeParks,
  probeWantsCredential,
  zipUnusableNote,
  zipVerdict,
  type SourceProbeReply,
} from "../../src/apps/deployables/sources/probe";

// The compose flow's PURE half (epic memql#4885, task memql#4891).
//
// "Deploy is out of reach until every app has a valid address", "a definite
// answer about the repository parks the flow" and "a package's kinds come
// from its manifest" are statements about these two modules, not about a
// picture of them -- the same split rail.ts and list.ts keep, and for the
// same reason: a rule asserted through render() is asserted through three
// layers that can each fail for unrelated reasons.

const DOMAIN = "memql.example.com";

function draft(over: Partial<ComposeDraft> = {}): ComposeDraft {
  return { ...EMPTY_DRAFT, ...over };
}

function address(over: Partial<AddressDraft> = {}): AddressDraft {
  return { ...EMPTY_ADDRESS, accountId: "self", ...over };
}

function reply(over: Partial<SourceProbeReply> = {}): SourceProbeReply {
  // `branches` and `manifest` are the two keys a GRANT makes answerable
  // (memql#4915). Both are always present on the wire and empty when there is
  // nothing to say, so the default here is what a pasted-token probe answers.
  return {
    host: "github.com",
    reachable: true,
    private: false,
    defaultBranch: "main",
    reason: "ok",
    branches: [],
    manifest: { ...EMPTY_MANIFEST },
    ...over,
  };
}

// ---------------------------------------------------------------------------
// The probe's answers
// ---------------------------------------------------------------------------

describe("what a probe reason is worth", () => {
  it("gives every reason the engine names a sentence", () => {
    // The reachable positive for the loop below: a reason this build has NO
    // name for renders nothing, so an all-non-empty result is evidence about
    // the table rather than about the function.
    expect(probeNote(reply({ reason: "something_new_the_engine_added" }))).toBe("");
    for (const reason of PROBE_REASON_CODES) {
      expect(probeNote(reply({ reason })), `${reason} has no sentence`).not.toBe("");
    }
  });

  it("says the design's fixed sentences, word for word", () => {
    expect(probeNote(reply())).toBe("public, default branch main");
    expect(probeNote(reply({ private: true }))).toBe(
      "private, and reachable under this credential -- default branch main",
    );
    expect(probeNote(reply({ reachable: false, reason: "not_found_or_private" }))).toBe("private, or not there");
    expect(probeNote(reply({ reachable: false, reason: "credential_cannot_see_it" }))).toBe(
      "this token cannot see it",
    );
    expect(probeNote(reply({ reachable: false, reason: "source_host_unsupported" }))).toBe(
      "only github.com today, or upload a zip",
    );
  });

  it("names the default branch as 'the default' when GitHub did not say", () => {
    expect(probeNote(reply({ defaultBranch: "" }))).toBe("public, default branch the default");
  });

  it("parks on an answer about the REPOSITORY and not on one about the probe", () => {
    // The split this module exists for (design H): the fetch is the
    // authority and the probe is a courtesy.
    for (const reason of [
      "not_found_or_private",
      "credential_cannot_see_it",
      "credential_not_found",
      "credential_revoked",
      "source_host_unsupported",
      // The two a GRANT adds (memql#4915). Each is a definite answer about
      // this repository whose repair is one click, so analyzing anyway would
      // fetch and refuse with the same information a round trip later.
      "reconnect_required",
      "repository_not_installed",
      "source_connection_unavailable",
      "source_repository_mismatch",
      "repository_not_accessible",
    ]) {
      expect(probeParks(reason), `${reason} must park`).toBe(true);
    }
    for (const reason of ["ok", "rate_limited", "", "something_new"]) {
      expect(probeParks(reason), `${reason} must not park`).toBe(false);
    }
    // `github_app_not_configured` is deliberately NOT a parking reason: it is
    // an operator's condition, the token path still works, and parking on it
    // would block a deploy this cluster can perform.
    expect(probeParks("github_app_not_configured")).toBe(false);
  });

  it("offers a credential only where one could change the answer", () => {
    expect(probeWantsCredential("not_found_or_private")).toBe(true);
    expect(probeWantsCredential("credential_cannot_see_it")).toBe(true);
    expect(probeWantsCredential("credential_revoked")).toBe(true);
    // No token makes github.com out of a gitlab URL, and a reachable
    // repository needs none.
    expect(probeWantsCredential("source_host_unsupported")).toBe(false);
    expect(probeWantsCredential("ok")).toBe(false);
    expect(probeWantsCredential("rate_limited")).toBe(false);
  });
});

describe("what a zip is", () => {
  it("reads BOTH at the root as a package, the way the engine does", () => {
    expect(zipVerdict({ isPackage: true, isBuiltSite: true, fileCount: 9, totalBytes: 10 })).toBe("package");
    expect(zipVerdict({ isPackage: false, isBuiltSite: true, fileCount: 9, totalBytes: 10 })).toBe("built_site");
    expect(zipVerdict({ isPackage: false, isBuiltSite: false, fileCount: 9, totalBytes: 10 })).toBe("neither");
  });

  it("reports what it counted rather than diagnosing", () => {
    const note = zipUnusableNote({ isPackage: false, isBuiltSite: false, fileCount: 1, totalBytes: 10 });
    expect(note).toContain("1 file");
    expect(note).toContain("memql-package.yaml");
    expect(note).toContain("index.html");
    // A possibility, named as one -- this build cannot tell a wrapped site
    // from an unbuilt source tree.
    expect(note).toContain("looks like this");
  });
});

// ---------------------------------------------------------------------------
// Which path, and whether it can move
// ---------------------------------------------------------------------------

describe("which path a draft is on", () => {
  it("is the package path for a repository and for a zip with a manifest", () => {
    expect(pathOf(draft({ choice: "repo" }), null)).toBe("package");
    expect(pathOf(draft({ choice: "zip" }), "package")).toBe("package");
  });

  it("is the hand-made path for a CI push and for a built-site zip", () => {
    expect(pathOf(draft({ choice: "ci" }), null)).toBe("handmade");
    expect(pathOf(draft({ choice: "zip" }), "built_site")).toBe("handmade");
  });

  it("is NO path until the zip has been probed, and none for a zip that is neither", () => {
    expect(pathOf(draft({ choice: "zip" }), null)).toBe("unknown");
    expect(pathOf(draft({ choice: "zip" }), "neither")).toBe("unknown");
    expect(pathOf(draft(), null)).toBe("unknown");
  });
});

describe("whether the source is answered", () => {
  it("wants a URL and a name for a repository, and refuses a parked probe", () => {
    expect(sourceReady(draft({ choice: "repo", repoUrl: "u", name: "n" }), null, false)).toBe(true);
    expect(sourceReady(draft({ choice: "repo", repoUrl: "", name: "n" }), null, false)).toBe(false);
    expect(sourceReady(draft({ choice: "repo", repoUrl: "u", name: "" }), null, false)).toBe(false);
    expect(sourceReady(draft({ choice: "repo", repoUrl: "u", name: "n" }), null, true)).toBe(false);
  });

  it("wants a KIND for a hand-made deployable and not for a package", () => {
    // A package declares each app's kind in its manifest and the report reads
    // it back; a built site and a CI push declare nothing.
    expect(sourceReady(draft({ choice: "zip", artifactId: "a", name: "n" }), "package", false)).toBe(true);
    expect(sourceReady(draft({ choice: "zip", artifactId: "a", name: "n" }), "built_site", false)).toBe(false);
    expect(sourceReady(draft({ choice: "zip", artifactId: "a", name: "n", kind: "spa" }), "built_site", false)).toBe(
      true,
    );
    expect(sourceReady(draft({ choice: "ci", name: "n" }), null, false)).toBe(false);
    expect(sourceReady(draft({ choice: "ci", name: "n", kind: "static" }), null, false)).toBe(true);
  });

  it("is never answered before a choice is made", () => {
    expect(sourceReady(draft(), null, false)).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// The addresses
// ---------------------------------------------------------------------------

describe("whether an address is answered", () => {
  it("takes a claimable slug and refuses a reserved or malformed one", () => {
    expect(addressReady(address({ slug: "shop" }), DOMAIN)).toBe(true);
    expect(addressReady(address({ slug: "api" }), DOMAIN)).toBe(false);
    expect(addressReady(address({ slug: "no" }), DOMAIN)).toBe(false);
    expect(addressReady(address({ slug: "" }), DOMAIN)).toBe(false);
  });

  it("treats an own domain as optional, and one still being typed as not answered", () => {
    expect(addressReady(address({ slug: "shop", ownDomain: "" }), DOMAIN)).toBe(true);
    expect(addressReady(address({ slug: "shop", ownDomain: "acme.com" }), DOMAIN)).toBe(true);
    expect(addressReady(address({ slug: "shop", ownDomain: "  " }), DOMAIN)).toBe(true);
    expect(addressReady(address({ slug: "shop", ownDomain: "." }), DOMAIN)).toBe(false);
  });
});

describe("which apps need placing", () => {
  const report = {
    deployables: [
      { name: "storefront", kind: "spa", path: "a", buildPlan: "", output: "", prebuilt: true },
      { name: "reports", kind: "static", path: "b", buildPlan: "", output: "", prebuilt: true },
      {
        name: "mobile",
        kind: "ios",
        path: "c",
        buildPlan: "skipped -- not offered on this cluster yet",
        output: "",
        prebuilt: false,
        problem: { code: "deployable_target_not_offered", message: "iOS is not offered", scope: "mobile", fatal: false },
      },
    ],
  };

  it("is the one hand-made deployable, whatever the report says", () => {
    expect(appsToPlace("handmade", report)).toEqual([""]);
  });

  it("skips an app the cluster does not offer -- nothing answers at a bundle id", () => {
    expect(appsToPlace("package", report)).toEqual(["storefront", "reports"]);
  });

  it("skips an app that already has a site: a placement is read on a FIRST deploy only", () => {
    expect(appsToPlace("package", report, ["storefront"])).toEqual(["reports"]);
    expect(appsToPlace("package", report, ["storefront", "reports"])).toEqual([]);
  });

  it("is empty with no report at all", () => {
    expect(appsToPlace("package", null)).toEqual([]);
  });
});

describe("whether Deploy is reachable", () => {
  it("wants every app answered, and NO app is not an answer", () => {
    const held = { storefront: address({ slug: "shop" }), reports: address({ slug: "reports" }) };
    expect(placementsComplete(["storefront", "reports"], held, DOMAIN)).toBe(true);
    expect(placementsComplete(["storefront", "reports", "docs"], held, DOMAIN)).toBe(false);
    // A flow with nothing to place is not a flow that is ready to deploy.
    expect(placementsComplete([], held, DOMAIN)).toBe(false);
  });

  it("fails on ONE bad address out of several", () => {
    const held = { storefront: address({ slug: "shop" }), reports: address({ slug: "api" }) };
    expect(placementsComplete(["storefront", "reports"], held, DOMAIN)).toBe(false);
  });
});

describe("whether a gate has any address left to ask for", () => {
  const app = (name: string, over: object = {}) => ({ name, kind: "spa", path: name, buildPlan: "", output: "dist", prebuilt: false, ...over });
  const reportOf = (...deployables: object[]) => ({ deployables }) as unknown as AnalysisReport;
  const refused = { problem: { code: "deployable_not_offered", message: "not offered", fatal: false } };

  it("has none when every app going out already has a site", () => {
    expect(everyAppPlaced(reportOf(app("storefront"), app("reports")), ["storefront", "reports"])).toBe(true);
  });

  it("has one while any app going out has no site", () => {
    expect(everyAppPlaced(reportOf(app("storefront"), app("reports")), ["storefront"])).toBe(false);
  });

  it("does not count an app the cluster refused, which publishes nothing", () => {
    expect(everyAppPlaced(reportOf(app("storefront"), app("ios", refused)), ["storefront"])).toBe(true);
  });

  it("is not satisfied by a run that would publish nothing at all", () => {
    expect(everyAppPlaced(null, ["storefront"])).toBe(false);
    expect(everyAppPlaced(reportOf(), ["storefront"])).toBe(false);
    expect(everyAppPlaced(reportOf(app("ios", refused)), ["ios"])).toBe(false);
  });

  it("reads only the app a scoped flow is about", () => {
    const report = reportOf(app("storefront"), app("reports"));
    expect(everyAppPlaced(report, ["storefront"], "storefront")).toBe(true);
    expect(everyAppPlaced(report, ["storefront"], "reports")).toBe(false);
  });
});

describe("the wire form of a placement", () => {
  it("composes the hostname and normalizes the own domain", () => {
    const made = placementsFrom(
      ["storefront"],
      { storefront: address({ slug: "Shop".toLowerCase(), ownDomain: "Shop.Acme.COM." }) },
      DOMAIN,
    );
    expect(made["storefront"]).toEqual({
      hostname: "shop.memql.example.com",
      // Nobody picked a client, so the app is the cluster's own (D12 below).
      accountId: "self",
      ownDomain: "",
      domains: ["shop.acme.com"],
      // An app that deploys says where its build goes (memql#5601): the run
      // keeps a recorded target when the confirm omits one.
      target: "candidate",
    });
  });

  it("preserves explicit ownership and never assigns blank work to the operator", () => {
    const blank = placementsFrom(["web"], { web: address({ slug: "web", accountId: "" }) }, DOMAIN);
    expect(blank["web"]!.accountId).toBe("");
    expect(addressReady(address({ slug: "web", accountId: "" }), DOMAIN)).toBe(false);

    const picked = placementsFrom(["web"], { web: address({ slug: "web", accountId: "acct-acme" }) }, DOMAIN);
    expect(picked["web"]!.accountId).toBe("acct-acme");

    const skipped = placementsFrom(["web"], { web: { ...address({ slug: "web" }), skip: true } }, DOMAIN);
    expect(skipped["web"]!.accountId).toBe("");
  });

  it("OMITS a half nobody answered rather than sending an empty one", () => {
    // An explicit "" is a value the pipeline reads: an empty accountId asks
    // for a tie to nobody, an empty ownDomain for a binding to nothing.
    expect(placementsPayload({ storefront: { hostname: "shop.example.com", accountId: "", ownDomain: "" } })).toEqual({
      storefront: { hostname: "shop.example.com" },
    });
    expect(
      placementsPayload({ storefront: { hostname: "shop.example.com", accountId: "acct-1", ownDomain: "acme.com" } }),
    ).toEqual({ storefront: { hostname: "shop.example.com", accountId: "acct-1", ownDomain: "acme.com" } });
    // An entry with nothing in it is dropped whole, so a package whose apps
    // all already have addresses sends no `placements` argument at all.
    expect(placementsPayload({ storefront: { hostname: "", accountId: "", ownDomain: "" } })).toEqual({});
  });
});

// ---------------------------------------------------------------------------
// Where the flow is
// ---------------------------------------------------------------------------

describe("the phase, read off the rows", () => {
  it("follows a package run through its own statuses", () => {
    const at = (runStatus: string) => phaseOf({ path: "package", runStatus, siteId: "", published: false });
    expect(at("")).toBe("composing");
    expect(at("analyzing")).toBe("analyzing");
    expect(at("awaiting_confirm")).toBe("awaiting_confirm");
    expect(at("building")).toBe("deploying");
    expect(at("staging_dsl")).toBe("deploying");
    expect(at("rolling")).toBe("deploying");
    expect(at("publishing")).toBe("deploying");
    expect(at("succeeded")).toBe("published");
    expect(at("refused")).toBe("stopped");
    expect(at("failed")).toBe("stopped");
  });

  it("reads a status this build does not know as still composing rather than as done", () => {
    // The least-asserting reading: a phase this build cannot place must not
    // claim the flow finished.
    expect(phaseOf({ path: "package", runStatus: "some_new_stage", siteId: "", published: false })).toBe("composing");
  });

  it("follows the hand-made path through what it created", () => {
    expect(phaseOf({ path: "handmade", runStatus: "", siteId: "", published: false })).toBe("composing");
    expect(phaseOf({ path: "handmade", runStatus: "", siteId: "site-1", published: false })).toBe("awaiting_confirm");
    expect(phaseOf({ path: "handmade", runStatus: "", siteId: "site-1", published: true })).toBe("published");
  });

  it("names the stop a run is MOVING at, and nothing while nothing moves", () => {
    expect(movingStopFor("analyzing", "analyzing")).toBe("whatItIs");
    expect(movingStopFor("deploying", "building")).toBe("build");
    expect(movingStopFor("deploying", "staging_dsl")).toBe("live");
    expect(movingStopFor("deploying", "publishing")).toBe("live");
    expect(movingStopFor("awaiting_confirm", "awaiting_confirm")).toBeNull();
    expect(movingStopFor("published", "succeeded")).toBeNull();
    expect(movingStopFor("composing", "")).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// The suggestions
// ---------------------------------------------------------------------------

describe("the suggestions", () => {
  it("names a repository source after its repository", () => {
    expect(suggestName(draft({ choice: "repo", repoUrl: "https://github.com/acme/storefront" }), "")).toBe(
      "storefront",
    );
    expect(suggestName(draft({ choice: "repo", repoUrl: "https://github.com/acme/storefront.git" }), "")).toBe(
      "storefront",
    );
  });

  it("names a zip source after the zip, without the extension", () => {
    expect(suggestName(draft({ choice: "zip" }), "storefront-build.zip")).toBe("storefront-build");
  });

  it("suggests nothing for a CI push, which has no source to read a name off", () => {
    expect(suggestName(draft({ choice: "ci" }), "")).toBe("");
  });

  it("seeds an address with a GENERATED name, never the app's own", () => {
    // Every source declares `storefront` and `web`, so the first person on a
    // cluster took those names and the second found them taken at the end of
    // the flow (2026-09-05). The seed is the Generate button's own draw.
    const seeded = seedAddress(() => 0);
    expect(seeded.accountId).toBe("");
    expect(seeded.ownDomain).toBe("");
    const [adjective, noun] = seeded.slug.split("-");
    expect(NICKNAME_WORDS).toContain(adjective);
    expect(NICKNAME_WORDS).toContain(noun);
    expect(seeded.slug).not.toBe("storefront");
  });
});

describe("the flow opened for ONE app (2026-09-05, D6)", () => {
  const report = {
    deployables: [
      { name: "storefront", kind: "spa", path: "a", buildPlan: "", output: "", prebuilt: true },
      { name: "web", kind: "spa", path: "b", buildPlan: "", output: "", prebuilt: true },
    ],
  };

  it("asks about that app alone, even when its sibling has no address either", () => {
    // The owner's case: `storefront`'s first deploy was refused, so neither
    // app had a site, and opening the flow for `web` asked about both.
    expect(appsToPlace("package", report, [], "web")).toEqual(["web"]);
  });

  it("asks about nothing when that app already has a site", () => {
    expect(appsToPlace("package", report, ["web"], "web")).toEqual([]);
  });

  it("asks about every unplaced app when the flow is not scoped", () => {
    expect(appsToPlace("package", report, [], "")).toEqual(["storefront", "web"]);
  });
});

describe("the cluster's verdict on an address (2026-09-05, D7)", () => {
  const ok = { state: "ok" as const, problem: "" };
  const taken = { state: "no" as const, problem: "taken" };
  const checking = { state: "checking" as const, problem: "" };

  it("is required before Deploy is reachable, when verdicts are supplied", () => {
    const held = { storefront: address({ slug: "shop" }) };
    const verdicts: Record<string, AddressVerdicts> = { storefront: { slug: ok } };
    expect(placementsComplete(["storefront"], held, DOMAIN, verdicts)).toBe(true);
    expect(placementsComplete(["storefront"], held, DOMAIN, { storefront: { slug: taken } })).toBe(false);
    expect(placementsComplete(["storefront"], held, DOMAIN, { storefront: { slug: checking } })).toBe(false);
    // Not asked yet is not an answer.
    expect(placementsComplete(["storefront"], held, DOMAIN, {})).toBe(false);
  });

  it("covers the client's own domain too, only when one is given", () => {
    const plain = address({ slug: "shop" });
    expect(addressChecked(plain, { slug: ok })).toBe(true);
    const withDomain = address({ slug: "shop", ownDomain: "www.acme.com" });
    expect(addressChecked(withDomain, { slug: ok })).toBe(false);
    expect(addressChecked(withDomain, { slug: ok, ownDomain: taken })).toBe(false);
    expect(addressChecked(withDomain, { slug: ok, ownDomain: ok })).toBe(true);
  });

  it("does not gate a skipped app on a verdict it never asked for", () => {
    const held = { storefront: address({ slug: "shop" }), web: address({ skip: true }) };
    expect(placementsComplete(["storefront", "web"], held, DOMAIN, { storefront: { slug: ok } })).toBe(true);
  });

  it("changes nothing when no verdicts are supplied at all", () => {
    const held = { storefront: address({ slug: "shop" }) };
    expect(placementsComplete(["storefront"], held, DOMAIN)).toBe(true);
  });
});

describe("one source, once (2026-09-05, D8)", () => {
  const pkg = (over: Partial<PackageRow>): PackageRow => ({
    id: "pkg-1",
    ownerUserId: "u-me",
    accountId: "self",
    name: "acme",
    sourceKind: "repo",
    repoUrl: "https://github.com/acme/widget",
    repoRef: "",
    credentialId: "",
    artifactId: "",
    deployedVersion: "",
    latestKnownVersion: "",
    updateAvailable: false,
    autoDeploy: false,
    declares: [],
    disabledDeployables: [],
    status: "active",
    createdAt: "2026-09-01T00:00:00Z",
    ...over,
  });

  it("reads every spelling of one repository as one", () => {
    for (const url of [
      "https://github.com/Acme/Widget",
      "https://github.com/acme/widget/",
      "https://github.com/acme/widget.git",
      "github.com/acme/widget",
      "git@github.com:acme/widget.git",
      "https://www.github.com/acme/widget",
    ]) {
      expect(normalizeRepoSource(url)).toBe("github.com/acme/widget");
    }
    expect(normalizeRepoSource("https://github.com/acme/widgets")).not.toBe("github.com/acme/widget");
  });

  it("finds the active source tracking the same repository at the same ref", () => {
    const existing = pkg({});
    expect(duplicateSource([existing], "https://github.com/ACME/widget.git", "", "main")).toBe(existing);
    // An EMPTY ref is the default branch, which the probe names -- so "" and
    // `main` are one ref here, which the engine's own guard cannot know.
    expect(duplicateSource([existing], "https://github.com/acme/widget", "main", "main")).toBe(existing);
    // ...and a different ref is a different source.
    expect(duplicateSource([existing], "https://github.com/acme/widget", "v2", "main")).toBeNull();
  });

  it("ignores an archived source: archiving is how a source is added again", () => {
    expect(duplicateSource([pkg({ status: "archived" })], "https://github.com/acme/widget", "", "main")).toBeNull();
  });

  it("holds Analyze back while a duplicate stands", () => {
    const d = draft({ choice: "repo", repoUrl: "https://github.com/acme/widget", name: "acme" });
    expect(sourceReady(d, null, false, null)).toBe(true);
    expect(sourceReady(d, null, false, pkg({}))).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// The two keys a grant adds to the probe's reply (epic memql#4915)
// ---------------------------------------------------------------------------

describe("reading the branches and the manifest a probe answered", () => {
  it("keeps the branch order the engine sent, because the default is first", () => {
    expect(branchNamesFrom(["main", "release", "spike"])).toEqual(["main", "release", "spike"]);
    // ...and the same list as the JSON text a builtin's reply row can carry.
    expect(branchNamesFrom('["trunk","dev"]')).toEqual(["trunk", "dev"]);
  });

  it("drops a member that is not a branch name rather than offering an empty option", () => {
    expect(branchNamesFrom(["main", "", "   ", 7, null])).toEqual(["main"]);
  });

  it("answers no branches for anything it cannot read, and never throws", () => {
    expect(branchNamesFrom(undefined)).toEqual([]);
    expect(branchNamesFrom("not json at all")).toEqual([]);
    expect(branchNamesFrom({ main: true })).toEqual([]);
  });

  it("projects the manifest summary field by field", () => {
    expect(
      manifestFrom({
        name: "acme-storefront",
        deployables: [{ name: "web", kind: "static", path: "clients/web" }],
        dslDomains: ["shop"],
      }),
    ).toEqual({
      name: "acme-storefront",
      deployables: [{ name: "web", kind: "static", path: "clients/web" }],
      dslDomains: ["shop"],
    });
  });

  it("drops a declared deployable with no name, which nothing could preview", () => {
    expect(manifestFrom({ deployables: [{ kind: "static", path: "clients/web" }] }).deployables).toEqual([]);
  });

  it("answers an empty summary for every shape it cannot read", () => {
    // EMPTY IS A VALID ANSWER AND NEVER A COMPLAINT: a repository with no
    // manifest, one that does not parse, and a reply this build cannot read
    // all render no preview and say nothing. The analysis is the authority.
    for (const value of [undefined, null, "", "not json", "[]", 7]) {
      expect(manifestIsEmpty(manifestFrom(value)), `${String(value)} is not empty`).toBe(true);
    }
    expect(manifestIsEmpty(EMPTY_MANIFEST)).toBe(true);
    // The reachable positive: a summary with anything in it is NOT empty.
    expect(manifestIsEmpty(manifestFrom({ name: "acme" }))).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// THE SKIP MUST SURVIVE THE WIRE
// ---------------------------------------------------------------------------
//
// `skip` was declared on Placement, documented at length, set correctly by
// `placementsFrom` and parsed correctly by the engine's `placementsArg` -- and
// dropped in between, because this function's return type was
// `Record<string, Record<string, string>>` and a boolean has nowhere to go in
// a string map. The engine then defaulted Skip to false and BUILT AND
// PUBLISHED the app the person had just chosen to leave out; because a fresh
// site starts at `draft`, the visible symptom was "skip creates a draft".
//
// Measured in production: a run whose `web` app was skipped recorded
// `"created": true` and a published bundleRef for it, with no skip refusal.
describe("a skipped app's address", () => {
  it("is not sent, because nobody was asked for one", () => {
    // The field is not rendered once an app is skipped, so the slug still in
    // `addresses` is the seeded SUGGESTION -- a value the person never saw.
    // Sending it would record a placement they did not choose.
    const out = placementsFrom(["web"], { web: { slug: "web", accountId: "", ownDomain: "", skip: true } }, "memql.example.com");
    expect(out["web"]).toEqual({ hostname: "", accountId: "", ownDomain: "", domains: [], skip: true });
  });

  it("is still sent for an app that is NOT skipped", () => {
    const out = placementsFrom(["web"], { web: { slug: "web", accountId: "", ownDomain: "" } }, "memql.example.com");
    expect(out["web"]!.hostname).toBe("web.memql.example.com");
  });
});

describe("a skipped placement on the wire", () => {
  it("carries skip through, so the engine's Skip guard can fire", () => {
    expect(
      placementsPayload({ web: { hostname: "web.example.com", accountId: "", ownDomain: "", skip: true } }),
    ).toEqual({ web: { hostname: "web.example.com", skip: true } });
  });

  it("survives even when the app has never been deployed and has no hostname", () => {
    // The memql#4930 case the engine's guard is written for: skipping an app
    // with no address must not send an entry with nothing in it, because an
    // entry dropped whole is an entry whose skip is dropped with it.
    expect(placementsPayload({ web: { hostname: "", accountId: "", ownDomain: "", skip: true } })).toEqual({
      web: { skip: true },
    });
  });

  it("omits skip entirely when it is not set, rather than sending false", () => {
    // The negative control, and the same rule the blank halves keep: an
    // explicit value is one the pipeline reads, so an unanswered half is
    // absent rather than defaulted.
    expect(placementsPayload({ web: { hostname: "web.example.com", accountId: "", ownDomain: "" } })).toEqual({
      web: { hostname: "web.example.com" },
    });
  });
});

describe("the run a flow opened for ONE app reads as its own", () => {
  const run = (over: Partial<DeploymentRow>): DeploymentRow =>
    ({
      id: "dep",
      packageId: "pkg-1",
      sourceVersion: "",
      status: "succeeded",
      report: null,
      dslVersion: "",
      deployables: [],
      snapshotArtifactId: "",
      buildLogTail: "",
      builtOn: null,
      error: null,
      requestedBy: "",
      automatic: false,
      nodeId: "",
      stoppedAt: "",
      startedAt: "",
      finishedAt: "",
      heartbeatAt: "",
      scopedTo: [],
      fromDeploymentId: "",
      createdAt: "",
      ...over,
    }) as DeploymentRow;

  it("skips a whole-source run that succeeded without ever placing this app", () => {
    // The defect: an inactive `web` opened its flow already FINISHED, reading
    // the source's old storefront-only success as its own.
    const old = run({ id: "old", deployables: [{ name: "storefront", siteId: "s", hostname: "shop.example.com", bundleRef: "", version: "", created: true }] });
    expect(runForScopedFlow([old], "web")).toBeNull();
    // ...and counts one that DID place it.
    expect(runForScopedFlow([old], "storefront")).toBe(old);
  });

  it("counts a run that is still a question about this app, scoped or not", () => {
    const parked = run({ id: "gate", status: "awaiting_confirm" });
    expect(runForScopedFlow([parked], "web")).toBe(parked);
    const refused = run({ id: "no", status: "refused", scopedTo: ["web"] });
    expect(runForScopedFlow([refused], "web")).toBe(refused);
    // A run scoped to a SIBLING is not this app's, whatever its status.
    expect(runForScopedFlow([run({ id: "sib", status: "building", scopedTo: ["storefront"] })], "web")).toBeNull();
  });

  it("takes the newest run that qualifies", () => {
    const newer = run({ id: "new", status: "analyzing", scopedTo: ["web"] });
    const older = run({ id: "old", deployables: [{ name: "web", siteId: "s", hostname: "web.example.com", bundleRef: "", version: "", created: true }] });
    expect(runForScopedFlow([newer, older], "web")).toBe(newer);
  });
});


describe("an analyzed DSL-only selection", () => {
  const report = { ok: true, dslChanges: true, dslDomains: [{ domain: "delivery", files: 2, constructs: { automation: 3 } }], deployables: [] };
  it("permits a changed logic-only package but rejects empty, unknown and failed analysis", () => {
    expect(dslOnlySelectionReady(report, {})).toBe(true);
    expect(dslOnlySelectionReady({ ...report, dslDomains: [] }, {})).toBe(false);
    expect(dslOnlySelectionReady({ ...report, dslChanges: undefined }, {})).toBe(false);
    expect(dslOnlySelectionReady({ ...report, ok: false }, {})).toBe(false);
    expect(dslOnlySelectionReady(null, {})).toBe(false);
  });
  it("never infers a skip for an unselected declared website", () => {
    const declared = { ...report, deployables: [{ name: "website", kind: "static", path: "clients/site", buildPlan: "build", output: "out", prebuilt: false }] };
    expect(dslOnlySelectionReady(declared, {})).toBe(false);
    expect(dslOnlySelectionReady(declared, { website: address({ skip: false }) })).toBe(false);
    expect(dslOnlySelectionReady(declared, { website: address({ skip: true }) })).toBe(true);
  });
});
