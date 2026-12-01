import { refusalSentence, type Dispatcher, type QueryClient, type Row } from "@znasllc-io/memql-sdk-core/client";
import { IdentityAdminClient } from "@znasllc-io/memql-sdk-core/identityadmin";

import { roleDisplayName } from "../../kit/RankMark";
import { flatten } from "../../kit/rows";
import { roleRungOf } from "../../system/roles";
import { accountRefusalSentence } from "./refusals";
import { accountIsArchived, accountName, SELF_ACCOUNT_ID, type AccountRow } from "./rows";

// People to place (client approval design 2026-11-28, step 4, D13): the people
// who are in no account, and the cluster's owner placing each one.
//
// THE CALLS, THE ROW PARSER AND THE SENTENCES, and nothing that draws. The
// list is `accountlessPeople`, one row per person, `{id, name, email, role,
// listed}` in the engine's order (integrations/accounts/placement.go); a place
// is `accountlessPlace {userId, accountId, role}`, answered `{placed: true}` or
// refused in words; Deactivate is the identity admin suspend the Users app's
// Deactivate sends, here with a reason. PlacementSection.tsx draws them.
//
// NOTHING HERE DECIDES WHO MAY. Both builtins declare `execute
// app:accounts/placement`, seeded on the owner role alone; their handlers ask
// for the caller's own signed-in session; and the engine refuses anybody the
// primary account does not name as its owner, and every place that would not
// count (component/memql/account_placement.go). What this file offers is what
// the engine accepts, so a choice it would refuse is not offered (DESIGN rule 5:
// Developer in an account the viewer does not own).

/** The part the section and both builtins require. */
export const PLACEMENT_RESOURCE = "app:accounts/placement";

/**
 * The roles a place gives, as the engine takes them: lowercase, exactly (it
 * refuses `Member`). Owner is never one: ownership changes by its own
 * operation (account_role_invalid).
 */
export type PlaceRole = "developer" | "admin" | "member" | "viewer";

/** One person in no account, as `accountlessPeople` answers them. */
export interface PersonToPlace {
  /** The bare user id, which `accountlessPlace` and the suspend take as they are. */
  id: string;
  name: string;
  email: string;
  /** Their stored cluster role: the only role a person in no account holds. */
  role: string;
  /**
   * Whether they were in no account on the day the list was recorded. Read
   * with the rest of the row and not drawn: every person here is placed the
   * same way, so it decides nothing the owner does on this page.
   */
  listed: boolean;
}

function text(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

/**
 * The people in the builtin's answer, in its order (by name, then id).
 *
 * A row with no id names nobody who can be placed, and is left out. An answer
 * of rows of which none names anybody is a failed read, never "everybody has an
 * account": the page would otherwise say a fact about the cluster that its
 * answer did not.
 */
export function peopleToPlaceFromRows(rows: readonly Row[]): PersonToPlace[] {
  const people: PersonToPlace[] = [];
  for (const raw of rows) {
    const row = flatten(raw);
    const id = text(row["id"]);
    if (id === "") continue;
    people.push({ id, name: text(row["name"]), email: text(row["email"]), role: text(row["role"]), listed: row["listed"] === true });
  }
  if (rows.length > 0 && people.length === 0) throw new Error("The cluster's answer about the people to place could not be read.");
  return people;
}

/** A person by name, falling back to their address, then their id. */
export function personName(person: PersonToPlace): string {
  return person.name || person.email || person.id;
}

/** A user id with its concept prefix stripped, so the session's spelling and a row's compare. */
function bare(id: string): string {
  const trimmed = id.trim();
  return trimmed.slice(trimmed.lastIndexOf(":") + 1);
}

/**
 * Whether `me` owns the account. Only an account's owner makes somebody a
 * Developer of it (D8), so it is what decides whether Developer is offered for
 * a client account, and whether its owner is anybody but the reader.
 */
export function ownsAccount(account: AccountRow, me: string): boolean {
  const owner = bare(account.ownerUserId);
  return owner !== "" && owner === bare(me);
}

/**
 * The client accounts a person can be placed in, by name: active ones (the
 * engine refuses any other, account_unavailable), and never the primary
 * account, which has an action of its own.
 */
export function placeableAccounts(accounts: readonly AccountRow[]): AccountRow[] {
  return accounts
    .filter((account) => account.id !== "" && account.id !== SELF_ACCOUNT_ID && !accountIsArchived(account))
    .sort((a, b) => accountName(a).localeCompare(accountName(b)) || a.id.localeCompare(b.id));
}

/** A role's rung, aliases resolved, so `writer` and `user` read as one role. */
function rung(role: string): string {
  const trimmed = role.trim();
  const fallback: Record<string, string> = { writer: "user", member: "user", reader: "viewer" };
  return roleRungOf(trimmed)?.slug ?? fallback[trimmed] ?? trimmed;
}

/**
 * The role the picker starts at: the one their cluster role already gives,
 * Member for a member and Viewer for anybody else. Confirming the primary
 * account as it stands then changes nothing about what they hold, and nobody is
 * raised by a press that did not choose to. The list never holds primary staff
 * (accountlessFrom leaves them out), so Admin and Developer are never where it
 * starts.
 */
export function startingRole(clusterRole: string): PlaceRole {
  return rung(clusterRole) === "user" ? "member" : "viewer";
}

/**
 * The cluster role a place in the primary account gives: the account role,
 * except that a Member is a `user` (the members operation's own mapping,
 * component/memql/account_access.go). Whatever role they held is replaced.
 */
export function clusterRoleAfter(role: PlaceRole): string {
  return role === "member" ? "user" : role;
}

/**
 * The confirmation of a place in the primary account. It says what the place
 * opens and, when the place changes their cluster role, what that becomes: a
 * role they held is replaced, and Admin or Developer makes them primary staff.
 */
export function primaryQuestion(person: PersonToPlace, role: PlaceRole): string {
  const after = clusterRoleAfter(role);
  const change = rung(person.role) === rung(after) ? "" : ` Their cluster role becomes ${roleDisplayName(after)}.`;
  return `Place ${personName(person)} in the primary account as ${roleDisplayName(role)}? It opens the primary account's shared work to them.${change}`;
}

/**
 * The confirmation of a place in a client account. Its owner is told by email
 * (D10: the owner places from outside the account, so the client is told),
 * except when there is nobody else to tell, which is when the engine writes no
 * notice (component/memql/account_placement.go): the reader owns the account,
 * the person placed owns it, or its owner is a primary person, whom the engine
 * does not write to about the primary side's own act. Only the last cannot be
 * told apart here, so the sentence says it.
 */
export function clientQuestion(person: PersonToPlace, account: AccountRow, role: PlaceRole, me: string): string {
  const owner = bare(account.ownerUserId);
  const told = ownsAccount(account, me) ? "You own it, so nobody is told."
    : owner !== "" && owner === bare(person.id) ? "They own it, so nobody is told."
      : "Its owner is told by email, unless they are a primary person.";
  return `Place ${personName(person)} in ${accountName(account)} as ${roleDisplayName(role)}? ${told}`;
}

/** The confirmation of a deactivation: the suspend the Users app's Deactivate makes, and what follows from it. */
export function deactivateQuestion(person: PersonToPlace): string {
  return `Deactivate ${personName(person)}? Their account is suspended and they leave this list. You can reactivate them in Users.`;
}

/** A refusal, as the section says it. */
export interface PlacementRefusal {
  /** What did not happen, in the surface's own words. */
  sentence: string;
  /** What the refusal's code means, from the account refusal table; "" for a code it does not know. */
  meaning: string;
  /** The cluster's own text, without the frames the server and the SDK put round it. */
  detail: string;
}

/**
 * A refused call in words, with the cluster's own text under them. The code's
 * meaning comes from the ONE account refusal table (refusals.ts); a code it does
 * not know keeps only the surface's sentence, because a guessed explanation of a
 * refusal this build does not know is how a fault gets mistaken for somebody's
 * mistake. `account_placement_refused` has no entry on purpose: it has five
 * causes, and its own sentence names the one that applied.
 */
export function placementRefusal(err: unknown, construct: string, sentence: string): PlacementRefusal {
  const raw = err instanceof Error ? err.message : String(err);
  return { sentence, meaning: accountRefusalSentence(err), detail: refusalSentence(err, construct).trim() || raw };
}

/** The three calls the section makes. */
export interface PlacementCalls {
  /** The people in no account, for the cluster's owner. */
  people(signal: AbortSignal): Promise<PersonToPlace[]>;
  /** Place one person; resolves when the engine answered that they are placed. */
  place(userId: string, accountId: string, role: PlaceRole): Promise<void>;
  /** Suspend one person with a reason, as the Users app's Deactivate does. */
  deactivate(userId: string, reason: string): Promise<void>;
}

/**
 * The calls over a connection, or null with none (not connected, which is not a
 * failed read). Deactivate rides the identity admin surface, which is the
 * dispatcher's, as the Users app's writes do (apps/users/actions.ts).
 */
export function placementCalls(connection: { query: QueryClient; dispatcher?: Dispatcher | null } | null): PlacementCalls | null {
  if (connection === null) return null;
  const { query } = connection;
  const admin = connection.dispatcher ? new IdentityAdminClient(connection.dispatcher) : null;
  return {
    people: async (signal) => peopleToPlaceFromRows((await query.accountlessPeople({}, { signal })).rows()),
    place: async (userId, accountId, role) => {
      const rows = (await query.accountlessPlace({ userId, accountId, role })).rows().map(flatten);
      // A success the reply does not say is not reported as one; the list is
      // read again whatever happened, so the page shows where the person is.
      if (!rows.some((row) => row["placed"] === true)) throw new Error("The cluster's answer about the placement could not be read.");
    },
    deactivate: async (userId, reason) => {
      if (admin === null) throw new Error("Not connected to the cluster, so nothing was written.");
      await admin.setUserSuspended(userId, true, reason);
    },
  };
}
