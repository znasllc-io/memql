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
// ONE PLACE, so the People tab and the domain rail cannot word one refusal two
// ways, and a code added later (an owner change's refusals, step 2) lands here.
// The code is read by the Users table's own parser (`refusalFrom`), which
// strips the SDK's call-name frame and matches the code strictly, so an
// ordinary error whose message holds a colon is never given a headline.
//
// A code with no entry answers "": the surface keeps its own neutral sentence.
// Inventing a friendly sentence for a refusal this build does not know is how a
// real fault gets mistaken for somebody's mistake.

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
};

/** The headline for an account refusal, or "" when this build does not know its code. */
export function accountRefusalSentence(err: unknown): string {
  return SENTENCES[refusalFrom(err).code] ?? "";
}
