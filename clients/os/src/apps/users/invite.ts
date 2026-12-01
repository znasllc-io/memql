import { accountIsArchived, domainIsVerified, type AccountRow } from "../accounts/rows";
import type { GroupRow } from "./rows";

// The Invite rail's five stops, as pure functions of the draft and the feeds.
//
// A RAIL, NOT A FORM, because inviting somebody has an ORDER: the address
// suggests which client they are joining, the account decides which roles can
// be given and by whom, and the roles and the account decide which groups are
// offered (program record, P8 -- composing is a rail, a record is a page).
//
// EVERY INVITATION NAMES ITS ACCOUNT (client approval design, step 4, D3; Task
// E1), so Account is a stop of its own and a required one. The engine decides
// whether the inviter may (component/identity/adminops,
// account_role_invitation.go); what this file decides is what is offered.

/** The primary account's own id: the one account created with the cluster. */
export const PRIMARY_ACCOUNT_ID = "self";

export interface InviteDraft {
  email: string;
  /**
   * The cluster role. On the primary account it is the role chosen from the
   * cluster's ladder, and the role there is what it means. On a client account
   * it is a role scoped to that account, or "" for the viewer of the cluster
   * every other client invitation lands its person as.
   */
  role: string;
  groupIds: string[];
  /** Whether the person has touched the Groups stop. */
  groupsTouched: boolean;
  /** The account the person joins: `self`, or a client account's id. */
  accountId: string;
  /**
   * The role the client account gives them: developer, admin, member or
   * viewer. Unused on the primary account, where the server reads it from the
   * cluster role.
   */
  accountRole: string;
  /** Whether the person has chosen the account, so a domain match prefills it once. */
  accountTouched: boolean;
}

export const EMPTY_INVITE: InviteDraft = {
  email: "",
  role: "",
  groupIds: [],
  groupsTouched: false,
  accountId: "",
  accountRole: "",
  accountTouched: false,
};

/** Whether the account is the primary account. */
export function isPrimaryAccount(accountId: string): boolean {
  return accountId === PRIMARY_ACCOUNT_ID;
}

/** The domain half of an address, lowercased. "" when there is not one. */
export function domainOf(email: string): string {
  const at = email.trim().toLowerCase().lastIndexOf("@");
  if (at < 0) return "";
  return email.trim().toLowerCase().slice(at + 1);
}

/**
 * The client whose VERIFIED domain matches this address, and who is taking
 * people on it.
 *
 * BOTH CONDITIONS, and neither is decoration. `joinOnDomain` off means the
 * client has a proven domain and has not asked for anyone arriving on it to be
 * placed, so prefilling their account would do by hand exactly what they turned
 * off. An UNVERIFIED domain proves nothing at all -- the engine refuses
 * `joinOnDomain` on one for that reason -- and matching on it would put a
 * stranger into a client's account on the strength of a name somebody typed.
 *
 * An archived client never matches: their account gives access to work nobody
 * is doing.
 */
export function domainMatch(email: string, accounts: readonly AccountRow[]): AccountRow | null {
  const domain = domainOf(email);
  if (domain === "") return null;
  return (
    accounts.find(
      (account) =>
        !accountIsArchived(account) &&
        account.joinOnDomain &&
        domainIsVerified(account) &&
        account.domain.trim().toLowerCase() === domain,
    ) ?? null
  );
}

/**
 * The groups an invitation into this account may carry: the account's own
 * custom groups and the groups of no account.
 *
 * The account's own group is not among them: the account IS that group's
 * answer, and the server adds it to a client invitation itself. A group of
 * another account is not among them either: the server refuses it (a group
 * belongs to the invitation's account, or to none), since it would put the
 * person in that account too.
 */
export function groupsForAccount(accountId: string, groups: readonly GroupRow[]): GroupRow[] {
  return groups.filter((g) => g.kind === "custom" && (g.accountId === "" || g.accountId === accountId));
}

/**
 * Whether the rail has been answered enough to send.
 *
 * THE ADDRESS, THE ACCOUNT AND THE ROLE, AND NOT THE GROUPS. Every invitation
 * names its account; the role that matters is the one the account decides by
 * -- the cluster role on the primary account, the account's own role on a
 * client account. Joining no group beyond the account is the ordinary case.
 *
 * Pass the draft as the rail reads it: a role the chosen account no longer
 * offers already blanked, so a stale choice reads as unanswered.
 */
export function inviteIsAnswered(draft: InviteDraft): boolean {
  if (draft.email.trim() === "" || !draft.email.includes("@") || draft.accountId === "") return false;
  return isPrimaryAccount(draft.accountId) ? draft.role.trim() !== "" : draft.accountRole.trim() !== "";
}

// The server's refusals of an invitation, by the stop whose value they are
// about. IdentityAdminMsg answers with a gRPC status and the server's sentence
// and no code of its own, so these are the sentences
// (component/identity/adminops), matched on the words that name the value.
// A GROUP's are asked first: "<group> belongs to another account" is about the
// group, though it names an account.
const GROUP_REFUSALS = ["belongs to another account", "names no group", "an archived group grants nothing"];
const ACCOUNT_REFUSALS = [
  // account_required
  "choose the account this person joins",
  // client_invitation_refused: the inviter does not manage that account.
  "only a manager of that client account",
  // The engine's own refusal of the inviter there (account_access_refused,
  // account_unavailable), which the invitation repeats.
  "account_access_refused",
  "account_access_unreadable",
  "account_unavailable",
];

/**
 * Which stop owns a refusal, so the server's sentence lands where the value
 * that caused it was entered.
 *
 * A refusal rendered at the bottom of a five-stop rail makes somebody re-read
 * all five to find out which one to change.
 */
export function stopForRefusal(code: string, detail: string): "who" | "account" | "role" | "groups" {
  if (code.startsWith("group_")) return "groups";
  const text = `${code} ${detail}`.toLowerCase();
  if (GROUP_REFUSALS.some((phrase) => text.includes(phrase))) return "groups";
  if (code === "account_required" || ACCOUNT_REFUSALS.some((phrase) => text.includes(phrase))) return "account";
  if (text.includes("role")) return "role";
  return "who";
}
