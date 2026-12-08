// MyAccess data shape, data only. No portal chrome (memql#4706).
//
// ===========================================================================
// THE PARSER THAT USED TO LIVE HERE IS GONE (memql#4775)
// ===========================================================================
// `parseProfileAccess` returned null unless `userId`, `primaryEmail` AND
// `role` were all non-blank. That is one of the two ways the shell came
// to believe nobody had a role: a credential with no address -- a PAT, an
// operator key, a service account, all of which the SDK's own `AccessSummary`
// says exist -- had its perfectly good role thrown away with it.
//
// It also had no caller left. Boot used to fetch the facts over HTTP and run
// them through it; the facts now arrive from `query.getMyAccess()` on the
// cluster stream, already typed, and are narrowed by `accessFromSummary` in
// `useResolvedAccess.ts` -- which is lenient about the email and says why.
// A dead strict parser beside a live lenient one is an invitation to use the
// wrong one.
//
// What stays here is the TYPE, which is the shell's own vocabulary for a
// session and is deliberately narrower than the wire summary: no requestId, no
// sessionId, nothing chrome does not render or gate on.

export interface ProfileAccess {
  userId: string;
  primaryEmail: string;
  /**
   * The cluster role's SLUG, as the person's `v1:identity:user` row carries it.
   *
   * IT WAS `role` AND IT WAS AN ENUM (epic memql#5166). The wire field
   * was `cluster_role`, the proto's `UserRole`, and an enum can only name the
   * roles the engine shipped -- so a role a cluster authored for itself arrived
   * as the value an unauthenticated caller gets, and the shell could not tell
   * "you hold a role I do not know" from "you hold none". The field is renamed
   * as well as retyped, because `role` was the camelCase of a wire field
   * that no longer exists and it named an enum.
   */
  role: string;
  /**
   * The role's DISPLAY NAME off the cluster's catalog ("Owner", "Support
   * Lead"). Empty when the slug ranks nowhere -- a role retired under its
   * holder, or a node whose catalog has not loaded.
   *
   * EMPTY IS A REAL ANSWER, not a gap to paper over: a surface renders the slug
   * it already holds rather than inventing a title for a role the engine will
   * refuse this person everything for.
   */
  roleName: string;
  /**
   * The role's rung, HIGHER == more privileged. Zero when the slug ranks
   * nowhere -- the answer rather than "unknown", because an unrankable role
   * admits nothing, which is what rank 0 means everywhere else in this model.
   *
   * Presentation only. `roleAdmits` resolves the actor's rung against the LIVE
   * ladder rather than trusting this number, so a stale rank cannot unlock a
   * surface; this is what the identity strip prints.
   */
  rank: number;
  /**
   * The groups this person is in, as MyAccess reports them (epic memql#5165,
   * section H).
   *
   * This membership summary accompanies identity so pickers can resolve the
   * caller's organization scope before an app opens. Organization group reads
   * are membership-bounded; global identity directory access remains separate.
   *
   * ABSENT OR EMPTY MEANS "NOT REPORTED" as well as "none", because a cluster
   * whose engine predates the field sends nothing. Every reader treats it as a
   * FALLBACK behind what it can read for itself, never as an authority --
   * which is also why it is OPTIONAL: a harness constructing a session by hand
   * is not making a claim about anybody's groups.
   */
  groups?: AccessGroup[];
  /** Resolved organization scope reported by the server; absence grants nothing. */
  accountIds?: string[];
  /**
   * Every account: the cluster acting for itself (the operator credential,
   * the server's own owner-role actors), which reaches every organization by
   * rule, so `accountIds` is empty and means all. MyAccess never says it of a
   * person.
   */
  everyAccount?: boolean;
  /**
   * A person whose role is unscoped at admin rank or above: the primary owner,
   * primary developers and primary admins (client approval design, step 1).
   * They are cluster staff, and they reach the primary account and the client
   * accounts in `accountIds`, not every client. Ask `isClusterStaff` rather
   * than this or `everyAccount` alone.
   */
  primaryStaff?: boolean;
  /** The sign-in session behind this connection; scopes the other-tab reload. */
  sessionId?: string;
  /**
   * The account this session acts in and how it was set. Both are absent on an
   * engine that predates account switching; that is deliberately different
   * from an empty account on an engine that supports the contract.
   */
  sessionAccountId?: string;
  sessionAccountSetBy?: string;
}

/**
 * Whether this session is the cluster's staff: a primary person, or the
 * cluster acting for itself.
 *
 * ONE PREDICATE FOR EVERY STAFF SURFACE (the people directory, access
 * requests, every owner's pipeline runs, the cluster organization as the
 * default). They used to ask `everyAccount`, because everybody at admin rank
 * and above was a standing member of every account. Since the client boundary
 * (client approval design, step 1) MyAccess says `everyAccount` only of the
 * cluster acting for itself and `primaryStaff` of such a person, and a shell
 * that kept asking `everyAccount` took those surfaces away from every primary
 * person. Which clients somebody may choose among is a different question,
 * answered by `accountIds` (apps/accounts/clientScope.ts).
 *
 * Presentation only, like every check in the shell: the engine decides each
 * read and write for itself.
 */
export function isClusterStaff(access: ProfileAccess | null | undefined): boolean {
  return access?.primaryStaff === true || access?.everyAccount === true;
}

/** One group, and the client it grants -- named, so a member can read it. */
export interface AccessGroup {
  id: string;
  name: string;
  kind: string;
  accountId: string;
  accountName: string;
}
