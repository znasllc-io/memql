// What an account's own refusals mean, said once (client approval, step 1).
//
// The account access builtins (`accountAccess`, `accountAccessUpdate`) and the
// account's own store refuse with a TYPED CODE and a sentence, joined as
// `"<code>: <sentence>"` (component/memql/account_access.go,
// account_authority_store.go). This table gives each code a headline in the
// reader's words; the server's sentence stays under it, verbatim, because it
// names the specific rule (whose role, which account) and a paraphrase would
// drop exactly that.
//
// ONE PLACE, so the People tab, the domain rail and People to place cannot word
// one refusal two ways, and a code added later (an owner change's refusals,
// step 2) lands here. The code is read by the Users table's own parser
// (`refusalFrom`), which strips the SDK's call-name frame and matches the code
// strictly, so an ordinary error whose message holds a colon is never given a
// headline.
//
// THE SERVER'S FRAME COMES OFF FIRST. A builtin's refusal is an engine error,
// and the server sends one as "MemQL engine failed to execute query. Details:
// <code>: <sentence>", which the SDK prefixes with the call's name
// (component/grpc/server.go, buildEngineErrorMessage; QueryClient.executeNamed).
// `refusalFrom` alone sees "MemQL engine ..." where the code should be and
// answers no code, so the SDK's `refusalSentence` takes both frames off before
// it reads, as the Access screen does (settings/access/useAccess.ts).
//
// A code with no entry answers "": the surface keeps its own neutral sentence.
// Inventing a friendly sentence for a refusal this build does not know is how a
// real fault gets mistaken for somebody's mistake.

import { refusalSentence } from "@znasllc-io/memql-sdk-core/client";

import { refusalFrom } from "../users/refusals";

const SENTENCES: Record<string, string> = {
  // The gate of account access: a reader the account has not made one of its
  // managers (somebody it has not added, or one it added below Admin), or a
  // person who is not active. Its sentence says which.
  account_access_refused: "Only this account's owner or one of its managers can do that.",
  // The members rule: a role at or above the writer's own, somebody who is not
  // in the account and is not primary staff, or a target outside the account.
  account_member_refused: "You cannot make that change to this account's people.",
  // Joining by domain, turned on by a primary person who is not a manager of
  // the client account (account_authority_store.go).
  account_domain_join_refused: "Only a manager of this account can turn on joining by domain.",
  // An account whose row names no owner, or more than one: its people do not
  // change until it has one (changeAccountAccess, and the placement of a
  // person in no account, account_placement.go). Its own sentence says "no
  // unambiguous owner", which is the rule and not what to look for.
  account_owner_required: "This account has no single owner yet.",
  // Changing a client account's owner (step 2): who may, and to whom. The
  // sentence under it names the rule that applied (primary staff, a role of
  // another account, not a member).
  account_transfer_refused: "The owner could not be changed that way.",
  // An owner invitation (issue, withdraw, accept). Identity admin refuses with
  // these reasons in its audit rows and a plain sentence on the wire, so they
  // reach this table only where the engine words them as a code.
  account_owner_invitation_refused: "Only the cluster's owner can invite a new owner.",
  account_owner_invitation_pending: "This account already has an owner invitation waiting.",
  account_owner_invitation_existing_person: "That address already belongs to a person here. Add them to the account, then make them its owner.",
  account_invitation_refused: "You cannot do that to this invitation.",
  account_invitation_lapsed: "This invitation can no longer be accepted.",
};

/** The headline for an account refusal, or "" when this build does not know its code. */
export function accountRefusalSentence(err: unknown): string {
  return SENTENCES[refusalFrom(refusalSentence(err)).code] ?? "";
}
