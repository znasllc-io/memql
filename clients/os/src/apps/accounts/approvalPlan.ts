import type { Row } from "@znasllc-io/memql-sdk-core/client";

import { roleDisplayName } from "../../kit/RankMark";
import { flatten } from "../../kit/rows";

// Client approval (client approval design 2026-11-28, step 1): the one-time
// pass the cluster owner previews and runs from Accounts.
//
// PURE READING OF ONE BUILTIN'S ROW, and the sentences the section says.
// `clientApprovalPreview` and `clientApprovalRun` both answer one row,
// `{kind: "clientApproval", done, completedAt, blocked, accounts,
// inNoAccount}` (integrations/accounts/approval.go), and everything here turns
// it into what ClientApproval.tsx draws. Nothing here decides who may: both
// builtins declare `execute app:accounts/approval`, seeded on the owner role
// alone, and their handlers also require the owner's own session and stored
// role.

/** The part the section and both builtins require. */
export const APPROVAL_RESOURCE = "app:accounts/approval";

export interface ApprovalPerson {
  /** The bare user id. */
  id: string;
  name: string;
  email: string;
}

export interface ApprovalPlace extends ApprovalPerson {
  /** The account role the place holds, which the run keeps. */
  role: string;
}

export interface ApprovalAccount {
  accountId: string;
  name: string;
  /** The owner change: both null when the owner stays, `ownerTo` alone for an
   *  account that named no owner and for the primary account recording its
   *  owner. */
  ownerFrom: ApprovalPerson | null;
  ownerTo: ApprovalPerson | null;
  /** Places that exist today and start to count, at the role they hold. */
  counted: ApprovalPlace[];
  /** Builders with no place, placed as Developer. */
  placed: ApprovalPerson[];
  /** The account's owner, when they are told. */
  told: ApprovalPerson | null;
}

export interface ApprovalPlan {
  /** The run was made earlier. */
  done: boolean;
  /** When, once done. Empty before. */
  completedAt: string;
  /** One sentence when the run cannot be made; empty otherwise. */
  blocked: string;
  accounts: ApprovalAccount[];
  /** Primary people in no client account afterwards. */
  inNoAccount: ApprovalPerson[];
}

/** The primary account's id, which a plan lists first when its row is to record its owner. */
const PRIMARY = "self";

function text(value: unknown): string {
  return typeof value === "string" ? value : "";
}

function person(value: unknown): ApprovalPerson | null {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return null;
  const row = value as Record<string, unknown>;
  const id = text(row["id"]);
  return id === "" ? null : { id, name: text(row["name"]), email: text(row["email"]) };
}

function people(value: unknown): ApprovalPerson[] {
  return Array.isArray(value) ? value.map(person).filter((p): p is ApprovalPerson => p !== null) : [];
}

function places(value: unknown): ApprovalPlace[] {
  if (!Array.isArray(value)) return [];
  const out: ApprovalPlace[] = [];
  for (const raw of value) {
    const p = person(raw);
    if (p !== null) out.push({ ...p, role: text((raw as Record<string, unknown>)["role"]) });
  }
  return out;
}

/**
 * The plan in the one row the builtin answers.
 *
 * A row that is not there is a failed read, never "nothing to do": the panel
 * would otherwise offer to run, on nothing, a pass it knows nothing about.
 */
export function approvalPlanFromRows(rows: readonly Row[]): ApprovalPlan {
  const row = rows.map(flatten).find((r) => r["kind"] === "clientApproval");
  if (row === undefined) throw new Error("The cluster's answer about client approval could not be read.");
  const accounts: ApprovalAccount[] = [];
  for (const raw of Array.isArray(row["accounts"]) ? row["accounts"] : []) {
    if (raw === null || typeof raw !== "object" || Array.isArray(raw)) continue;
    const a = raw as Record<string, unknown>;
    const accountId = text(a["accountId"]);
    if (accountId === "") continue;
    accounts.push({
      accountId,
      name: text(a["name"]),
      ownerFrom: person(a["ownerFrom"]),
      ownerTo: person(a["ownerTo"]),
      counted: places(a["counted"]),
      placed: people(a["placed"]),
      told: person(a["told"]),
    });
  }
  return {
    done: row["done"] === true,
    completedAt: text(row["completedAt"]),
    blocked: text(row["blocked"]),
    accounts,
    inNoAccount: people(row["inNoAccount"]),
  };
}

/** A user id with its concept prefix stripped, so the session's spelling and a plan's compare. */
function bare(id: string): string {
  const trimmed = id.trim();
  return trimmed.slice(trimmed.lastIndexOf(":") + 1);
}

/** A person by name, falling back to their email, then their id. */
export function personName(p: ApprovalPerson): string {
  return p.name || p.email || p.id;
}

/** "you" for the reader, their name for anybody else. */
function whom(p: ApprovalPerson, me: string): string {
  return me !== "" && bare(p.id) === bare(me) ? "you" : personName(p);
}

function count(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

function joined(parts: readonly string[]): string {
  if (parts.length <= 1) return parts.join("");
  return `${parts.slice(0, -1).join(", ")} and ${parts[parts.length - 1]}`;
}

/** An account by its name, or its id when it has none. */
export function accountName(account: ApprovalAccount): string {
  return account.name || account.accountId;
}

/**
 * The account's owner change, "" when the owner stays. It is the value of the
 * account's Owner fact, under a heading that already names the account, so it
 * does not name it again. `past` says what a run did rather than what it will
 * do.
 */
export function ownerSentence(account: ApprovalAccount, me: string, past: boolean): string {
  if (account.ownerTo === null) return "";
  const to = whom(account.ownerTo, me);
  if (account.accountId === PRIMARY) return past ? `Recorded ${to} as its owner.` : `Records ${to} as its owner.`;
  if (account.ownerFrom === null) return past ? `Moved to ${to}.` : `Moves to ${to}.`;
  const from = whom(account.ownerFrom, me);
  return past
    ? `Moved from ${from} to ${to}. ${from === "you" ? "You stayed" : `${from} stayed`} in it as a Developer.`
    : `Moves from ${from} to ${to}. ${from === "you" ? "You stay" : `${from} stays`} in it as a Developer.`;
}

/** A place as one line: who, and the role it counts at. */
export function placeLine(place: ApprovalPlace): string {
  return `${personName(place)}, ${roleDisplayName(place.role)}`;
}

/** Whether a plan changes anything at all. */
export function planChanges(plan: ApprovalPlan): boolean {
  return plan.accounts.length > 0;
}

/**
 * The run's confirmation, which restates the counts. A plan that changes
 * nothing still runs, because the run is what records that the installation
 * was looked at, and the question says so.
 */
export function runQuestion(plan: ApprovalPlan, me: string): string {
  const parts: string[] = [];
  const primary = plan.accounts.find((a) => a.accountId === PRIMARY && a.ownerTo !== null);
  if (primary?.ownerTo) parts.push(`the primary account records ${whom(primary.ownerTo, me)} as its owner`);
  const moving = plan.accounts.filter((a) => a.accountId !== PRIMARY && a.ownerTo !== null);
  if (moving.length > 0) {
    const to = whom(moving[0]!.ownerTo!, me);
    parts.push(`${count(moving.length, "account moves", "accounts move")} to ${to}`);
  }
  const counted = plan.accounts.reduce((n, a) => n + a.counted.length, 0);
  if (counted > 0) parts.push(`${count(counted, "place starts", "places start")} to count`);
  const placed = plan.accounts.reduce((n, a) => n + a.placed.length, 0);
  if (placed > 0) parts.push(`${count(placed, "person is", "people are")} placed as a Developer`);
  const told = plan.accounts.filter((a) => a.told !== null).length;
  if (told > 0) parts.push(`${count(told, "owner is", "owners are")} told`);
  if (parts.length === 0) return "Run client approval? Nothing changes; the run records that this cluster was looked at. It runs once.";
  const sentence = joined(parts);
  return `Run client approval? ${sentence.charAt(0).toUpperCase()}${sentence.slice(1)}. It runs once.`;
}

/** When the run was made, in the reader's words; "" when there is no time to show. */
export function completedOn(plan: ApprovalPlan): string {
  const at = new Date(plan.completedAt);
  return plan.completedAt === "" || Number.isNaN(at.getTime())
    ? ""
    : at.toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" });
}
