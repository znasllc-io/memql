import type { SiteHealth } from "./health";
import { measuredAvailability } from "./health";
import { rowString, type Row } from "@znasllc-io/memql-sdk-core/client";

import { boolOr, flatten } from "../../kit/rows";

// The wire rows this app renders, projected into the shapes its surfaces read.
//
// PURE, and separate from every component, for the reason apps/users/rows.ts
// is: a projection asserted through render() is asserted through three layers
// that can each fail for unrelated reasons. Everything here is a function of a
// row, unit-testable with no browser, no cluster and no React -- which is what
// lets the LIST, the DETAIL and the MAP be checked against the same fixtures
// and therefore be checked against each other.

// `flatten` and `boolOr` moved to kit/rows.ts when the third app copied them
// (memql#4721); the reasoning they carried -- seed rows and CDC envelopes must
// project identically, and an absent boolean takes the concept's own default
// -- moved with them. `flatten` is re-exported because it was already part of
// this module's surface (the page's zip picker reads it).
export { flatten };

function objectOf(row: Row, key: string): Record<string, unknown> {
  const v = row[key];
  if (v && typeof v === "object" && !Array.isArray(v)) return v as Record<string, unknown>;
  return {};
}

/**
 * An object field whose values are meant to be plain strings, keeping only
 * the entries that ARE strings.
 *
 * The server's guard admits nothing else, so a number here is a raw write
 * that bypassed it. Dropping the entry rather than stringifying it keeps the
 * editor honest: what it shows is what a save would send back, and coercing
 * would let somebody "save" a value they never typed.
 */
function stringMapOf(row: Row, key: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(objectOf(row, key))) {
    if (typeof v === "string") out[k] = v;
  }
  return out;
}

/**
 * An object of objects whose values are meant to be plain strings -- the
 * per-store settings (memql#5602) -- read the way the EDGE reads it
 * (component/edge/edge.go `rowStoreSettings`): each store's object keeps only
 * its string values, and a store entry that is not an object is dropped whole.
 * The guard admits neither, so either is a raw write that bypassed it, and an
 * editor showing it would show a value the served document never carries.
 */
function storeMapOf(row: Row, key: string): Record<string, Record<string, string>> {
  const out: Record<string, Record<string, string>> = {};
  const stores = objectOf(row, key);
  for (const id of Object.keys(stores)) {
    const entry = stores[id];
    if (entry && typeof entry === "object" && !Array.isArray(entry)) out[id] = stringMapOf(stores as Row, id);
  }
  return out;
}

/**
 * The values `v1:platform:site.status` declares.
 *
 * ONE LIST, and the type below is derived from it rather than restated. The
 * two used to be written separately -- a union type and a runtime allowlist in
 * `siteFromRow` -- and that is a shape that cannot survive the enum growing:
 * `archived` arrived with the packages epic (memql#4794), went into the type,
 * and was silently normalised to "" by the projection, so every archived row
 * reached its component with a BLANK status. The Archived filter would have
 * listed rows that did not say they were archived.
 *
 * It was inert until the fourth value existed, which is why it survived: with
 * exactly three members the allowlist dropped nothing. Deriving the type from
 * the list makes the next value one edit instead of two, and makes a missed
 * one a type error rather than an empty string.
 */
export const SITE_STATUSES = ["draft", "live", "disabled", "archived"] as const;

/** A declared status, or "" for a row the fold has not filled. `archived` is
 *  the end of the D10 lifecycle and the edge answers 404 for it -- to the
 *  internet an archived site is gone rather than paused. */
export type SiteStatus = (typeof SITE_STATUSES)[number] | "";

/** Narrows a wire string to a declared status. The ONE runtime gate, reading
 *  the same list the type is built from. */
export function isSiteStatus(value: string): value is SiteStatus {
  return (SITE_STATUSES as readonly string[]).includes(value);
}

export interface SiteRow {
  health?: SiteHealth;
  id: string;
  /** EMPTY means CLUSTER-OWNED -- the seeded MemQL OS row is the case. */
  ownerUserId: string;
  hostname: string;
  /** spa | static | shopify_storefront, or "" on a row the fold has not filled. */
  kind: string;
  status: SiteStatus;
  bundleRef: string;
  /** Provenance: the Library artifact this bundle was published from, if any. */
  artifactId: string;
  title: string;
  notes: string;
  apiProxy: boolean;
  /** The shopper surface: a pack's declared forms and reads on this
   *  deployable's own origin. Off by default; absent reads as off. */
  shopperForms: boolean;
  /** Blocks deletion. The MemQL OS row; it does NOT branch the serving path. */
  systemOwned: boolean;
  deleted: boolean;
  binding: Record<string, unknown>;
  /**
   * The CANDIDATE VERSION: a published bundle beside the one that serves
   * (epic memql#5531). Empty is the ordinary state and means this deployable
   * has nothing being exercised. Promotion copies it onto `bundleRef` and
   * clears it, which is why rollback needs nothing new -- pointing the bundle
   * back at the previous version is still one write.
   */
  candidateRef: string;
  /**
   * The store the CANDIDATE is exercised against -- {storeId} naming a
   * DEVELOPMENT store, the same one-key shape `binding` carries. Separate
   * from `binding` so a version being proved can never reach the store
   * shoppers reach.
   */
  previewBinding: Record<string, unknown>;
  /**
   * The key-values this app reads at load (epic memql#4906, decision P7),
   * merged by the edge into the deployable's runtime-config document. Plain
   * strings only -- a non-string on the row is a raw write that bypassed the
   * server's guard, and keeping it here would put a value in an editor that
   * cannot be saved back.
   */
  settings: Record<string, string>;
  sandboxSettings?: Record<string, string>;
  /**
   * The values that belong to ONE STORE rather than to the site (memql#5602):
   * a BARE store id to that store's own key-values. The edge merges the entry
   * of the store the in-force binding names over `settings` -- Production's,
   * or on the Testing destination the preview binding's -- so a Customer
   * Account API client reaches only the store it belongs to. Storefronts only;
   * plain strings only, for `settings`' reason.
   */
  storeSettings: Record<string, Record<string, string>>;
  /**
   * The client this deployable is FOR (epic memql#4800, D5). Optional, and a
   * plain reference with no read effect -- a site with no tie lists, resolves
   * and serves exactly as it always has.
   */
  accountId: string;
  /**
   * The package this site was deployed from (epic memql#4794, D7), or "" for
   * a hand-made site. The page joins a deployable to its SOURCE through it;
   * a site with none is its own source, and its bundle form says which.
   */
  packageId: string;
  /** The manifest deployable name this site serves; "" whenever packageId is. */
  packageDeployableName: string;
  /** Calls are on: the engine offers its calls-testers access-code gate, package or not. */
  calls: boolean;
  createdAt: string;
}

export function siteFromRow(raw: Row): SiteRow {
  const row = flatten(raw);
  const status = rowString(row, "status");
  return {
    id: rowString(row, "id"),
    ownerUserId: rowString(row, "ownerUserId"),
    hostname: rowString(row, "hostname"),
    kind: rowString(row, "kind"),
    status: isSiteStatus(status) ? status : "",
    bundleRef: rowString(row, "bundleRef"),
    artifactId: rowString(row, "artifactId"),
    title: rowString(row, "title"),
    notes: rowString(row, "notes"),
    apiProxy: boolOr(row, "apiProxy", false),
    shopperForms: boolOr(row, "shopperForms", false),
    systemOwned: boolOr(row, "systemOwned", false),
    // `deleted` DEFAULTS FALSE on the concept, so absent is not deleted --
    // reading absent as deleted would empty the list on the first folded event
    // that did not touch the field.
    deleted: boolOr(row, "deleted", false),
    binding: objectOf(row, "binding"),
    candidateRef: rowString(row, "candidateRef"),
    previewBinding: objectOf(row, "previewBinding"),
    settings: stringMapOf(row, "settings"),
    sandboxSettings: stringMapOf(row, "sandboxSettings"),
    storeSettings: storeMapOf(row, "storeSettings"),
    accountId: rowString(row, "accountId"),
    packageId: rowString(row, "packageId"),
    packageDeployableName: rowString(row, "packageDeployableName"),
    calls: boolOr(row, "calls", false),
    createdAt: rowString(row, "createdAt"),
  };
}

/**
 * What to call a deployable.
 *
 * The hostname, because that is what it IS -- an operator looking for a site
 * is looking for the host it answers at, and `title` is a label somebody may
 * never have set. NEVER blank: a nameless row is indistinguishable from a row
 * that failed to render.
 */
export function siteName(site: SiteRow): string {
  if (site.hostname.trim() !== "") return site.hostname;
  if (site.title.trim() !== "") return site.title;
  return site.id;
}

/**
 * Live now.
 *
 * `draft` resolves for nobody and `disabled` answers 503; only `live` is
 * being served, and that is what the row's dot is about.
 */
export function siteIsCurrent(site: SiteRow): boolean {
  return site.status === "live";
}

/**
 * The status trio (spec section F): live = the accent green, draft = muted,
 * disabled = pending amber.
 *
 * `disabled` gets the WARN tone rather than the error one on purpose: a
 * deliberately paused site answering 503 is a state somebody chose, not a
 * fault -- which is the same distinction that made `disabled` a separate value
 * from a deleted row in the first place.
 */
export type StatusTone = "ok" | "muted" | "warn";

export function statusTone(site: SiteRow): StatusTone {
  if (site.status === "live") return measuredAvailability(site) === "Live" ? "ok" : measuredAvailability(site) === "Unavailable" ? "warn" : "muted";
  if (site.status === "disabled") return "warn";
  // draft and archived are both "not serving", and they read the same here
  // deliberately: the difference between them is HISTORY, which the archived
  // chip and the Archived filter carry, not liveness.
  return "muted";
}

/**
 * The same three states in the SHELL'S OWN dot language, which has three tones
 * and one of them is silence.
 *
 * The kit's `ProvenanceDot` is green = reachable now, amber = not reachable,
 * unknown = NO DOT, and it renders the dock's "running", the connection state
 * and the fleet's "online" -- so aliveness reads identically everywhere. This
 * maps onto it rather than inventing a fourth dot:
 *
 *   live      -> reachable.    It is being served.
 *   disabled  -> unreachable.  It WAS serving and somebody paused it; a 503
 *                              rather than a 404 exists precisely so that is
 *                              distinguishable, and amber is what the shell
 *                              says "not reachable" with.
 *   draft     -> unknown, so NO dot. A site nobody has published yet has never
 *                been reachable, and painting a screen of new deployables amber
 *                would alarm somebody about the normal case. The muted WORD
 *                beside it is the whole statement.
 */
export function statusDotTone(site: SiteRow): "reachable" | "unreachable" | "unknown" {
  if (site.status === "live") return measuredAvailability(site) === "Live" ? "reachable" : measuredAvailability(site) === "Unavailable" ? "unreachable" : "unknown";
  if (site.status === "disabled") return "unreachable";
  // draft and archived both get NO dot, which is what `unknown` renders. An
  // archived site is not "unreachable" in the sense the amber dot means --
  // nothing is wrong with it, it is filed -- and the chip beside it says which.
  return "unknown";
}

/** Cluster-owned rows carry no owner (MemQL OS is the seeded site). */
export function siteIsClusterOwned(site: SiteRow): boolean {
  return site.ownerUserId.trim() === "";
}

/**
 * Who a row belongs to, in a word.
 *
 * A cluster owner's list is every deployable in the cluster; everyone else's
 * is their own plus every site tied to an account whose group they are in
 * (`sitesAll` carries no caller term -- the concept's tier decides, memql#5303
 * D4). So "yours" is informative for both, and "another owner" is a row the
 * tie admitted. It is rendered in every case, because a list that changes its
 * columns with the reader's role is one that cannot be described to somebody
 * over a call.
 */
export function ownerLabel(site: SiteRow, viewerUserId: string): string {
  if (siteIsClusterOwned(site)) return "cluster-owned";
  if (viewerUserId !== "" && site.ownerUserId === viewerUserId) return "yours";
  return "another owner";
}

/**
 * What counts as a CHANGE to a deployable.
 *
 * ONE definition, read by the Deployables list (inside the group fingerprint
 * `list.ts` composes) and by the app-level `useArrivals` the map draws from.
 * Two literals would be two literals that can disagree, and the disagreement
 * is visible: the list pulses a row while the map beside it does not, in an
 * app whose whole point is that the two are the same rows.
 *
 * A site row carries no liveness field -- there is no `lastSeenAt` here to turn
 * the surface into a strobe -- so the risk this guards against is the opposite
 * one: leaving `bundleRef` out would make the app's headline event, a publish,
 * arrive in silence.
 */
export function siteFingerprint(site: SiteRow): string {
  return `${site.hostname}|${site.kind}|${site.status}|${site.bundleRef}|${site.artifactId}|${site.title}`;
}

// ---------------------------------------------------------------------------
// The bundle reference, and its three usage forms
// ---------------------------------------------------------------------------

/**
 * `bundleRef` is a URI with three usages, and which one it is decides how a
 * deploy and a rollback WORK -- so the form is the useful reading and the URI
 * is the detail underneath it.
 *
 *   `file:///app/os` and
 *   `file:///app/vscode-site`   the built-in platform sites: MemQL OS and the
 *                               VS Code extension page. Both ship in the image
 *                               and change with an installation update.
 *   `file:///app/sites/<name>`  a site baked into the edge image at build
 *                               time: same image roll.
 *   `blob://sites/<id>/<v>/`    an uploaded bundle in object storage: deploy
 *                               is an upload plus a row flip, rollback is one
 *                               row write.
 *
 * A fourth answer is `other`, and it is deliberately not folded into one of
 * the three: a reference nobody recognises is a fact worth showing as itself
 * rather than being described as something it may not be.
 */
export type BundleForm = "none" | "baked-platform" | "baked-site" | "uploaded" | "other";

export const BAKED_PLATFORM_REF = "file:///app/os";

/** Exact built-in references from the platform seeds, never a file-path prefix. */
export function builtInSiteName(bundleRef: string): string {
  switch (bundleRef.trim()) {
    case BAKED_PLATFORM_REF:
      return "MemQL OS";
    case "file:///app/vscode-site":
      return "VS Code";
    default:
      return "";
  }
}

export function bundleForm(bundleRef: string): BundleForm {
  const ref = bundleRef.trim();
  if (ref === "") return "none";
  if (builtInSiteName(ref)) return "baked-platform";
  if (ref.startsWith("file:///app/sites/")) return "baked-site";
  if (ref.startsWith("blob://sites/")) return "uploaded";
  return "other";
}

export function bundleFormLabel(form: BundleForm): string {
  switch (form) {
    case "none":
      return "no bundle";
    case "baked-platform":
      return "Built-in site";
    case "baked-site":
      return "baked site";
    case "uploaded":
      return "uploaded bundle";
    default:
      return "unrecognised reference";
  }
}

/** What the form MEANS for the next deploy, in one sentence. */
export function bundleFormNote(form: BundleForm): string {
  switch (form) {
    case "none":
      return "This deployable names no bundle, so there is nothing to serve.";
    case "baked-platform":
      return "Included with MemQL. This site changes when the installation is updated or restored to a previous release.";
    case "baked-site":
      return "Baked into the edge image at build time. Deploy and rollback are an image roll, not a row write.";
    case "uploaded":
      return "An uploaded bundle in object storage. A deploy is an upload plus a row flip; a rollback is one row write.";
    default:
      return "Not one of the three references this cluster serves. It is shown as it is stored rather than described as something it may not be.";
  }
}

// ---------------------------------------------------------------------------
// The Shopify binding
// ---------------------------------------------------------------------------

/**
 * The `v1:shopify:store` row this storefront is bound to, or "" when it is
 * bound to none (epic memql#5530, issue memql#5538).
 *
 * THE ROW IS THE RECORD AND THE BINDING ONLY NAMES IT. The binding used to
 * carry `{storeDomain, storefrontTokenRef}` -- a COPY of two fields the store
 * row already held, edited in two places at two authorization tiers. It names
 * the store now, and the domain the page calls, the NAME of the secret holding
 * its Storefront token, its scopes, its plan and its status are all read from
 * the store. That is what makes an edit to a store reach every storefront
 * bound to it with no second write.
 *
 * NOTHING HERE READS THE OLD SHAPE. Pre-release means no shim: a row still
 * carrying the copy is one the migration converts, and a fallback read would
 * keep the duplication alive in the one place a person looks at it.
 */
export function boundStoreId(site: SiteRow): string {
  const v = site.binding["storeId"];
  return typeof v === "string" ? v.trim() : "";
}

/**
 * The DEVELOPMENT store this deployable's candidate is exercised against, or
 * "" when none is attached (epic memql#5531).
 *
 * A SEPARATE READER, not a parameter on the one above, because the two answer
 * different questions and confusing them is the failure the whole preview
 * feature exists to prevent. One names the store shoppers reach; the other
 * names the one a version is proved against, and a surface that read the wrong
 * field would point a test payment at a merchant's real orders.
 */
export function previewStoreId(site: SiteRow): string {
  const v = site.previewBinding["storeId"];
  return typeof v === "string" ? v.trim() : "";
}

/** Whether this deployable has a version being exercised beside the one it serves. */
export function hasCandidate(site: SiteRow): boolean {
  return site.candidateRef.trim() !== "";
}

// ---------------------------------------------------------------------------
// Addresses and grouping
// ---------------------------------------------------------------------------

/**
 * Where the thing actually IS.
 *
 * ALWAYS https, never the shell's own protocol. Locally the front door
 * terminates TLS with an mkcert wildcard and in the cloud with a real
 * certificate, so a hosted site is https in both; deriving the scheme from
 * `window.location` would only ever be a way to be wrong on a dev server.
 * Returns "" for a blank hostname, so a caller renders nothing rather than a
 * link to `https:///`.
 */
export function liveUrlFor(hostname: string): string {
  const host = hostname.trim().toLowerCase();
  return host === "" ? "" : `https://${host}/`;
}

/**
 * The domain a hostname belongs to -- the map's grouping key.
 *
 * THREE OR MORE LABELS: drop the first, because every site this cluster serves
 * is a SINGLE label under the domain (memql#3767) and the wildcard Ingress rule
 * matches exactly one. So `shop.memql.example.com` groups under
 * `memql.example.com` alongside `www.memql.example.com`.
 *
 * TWO OR FEWER: the hostname IS the domain. An apex (`example.com`) has no
 * label to drop, and dropping one would group it under `com` -- which is not a
 * domain this or any cluster serves, and would put every unrelated apex in the
 * same box. A cluster-owner's custom apex therefore forms its own group, which
 * is what it is.
 */
export function domainOf(hostname: string): string {
  const host = hostname.trim().toLowerCase().replace(/\.$/, "");
  if (host === "") return "";
  const labels = host.split(".");
  if (labels.length <= 2) return host;
  return labels.slice(1).join(".");
}
