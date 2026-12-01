// The identity-administration surface (memql#3324): the writes the
// server-rendered /admin/* console owned, reachable from a browser.
//
// ===========================================================================
// AUTHORIZATION IS SERVER-SIDE, ALWAYS. NOTHING HERE CHECKS A ROLE.
// ===========================================================================
// Every method below is refused by the engine for a caller below OWNER or
// ADMIN, in component/identity/adminops, against the role the stream
// interceptor verified -- not against anything this file or its callers
// believe. A refusal arrives as an IdentityAdminError with
// CODE_PERMISSION_DENIED and carries the id of the `admin_auth_forbidden`
// audit event the refusal wrote.
//
// A console MAY hide an action its operator cannot take; that is presentation,
// and the honest kind, because showing a button that always fails teaches
// nobody who can. It is not a control, and editing a boolean in a browser
// changes nothing about the answer.
//
// EVERY CALL IS AUDITED, including the ones that fail. `auditEventId` comes
// back on success and refusal alike; surface it to the operator and quote it
// in support threads, exactly as the deploy console's ActionResult does.

import type { Dispatcher } from "../client/dispatcher.js";
import { newShortId } from "../client/id.js";
import { readServerPayload } from "../client/wire.js";
import type {
  IdentityAdminClusterSettingsPayload,
  IdentityAdminRequestPayload,
  IdentityAdminResultPayload,
  IdentityAdminUserProfilePayload,
} from "../client/wire.js";

/** Canonical gRPC codes this surface returns. */
const GRPC_CODE_NAMES: Record<number, string> = {
  0: "OK",
  3: "INVALID_ARGUMENT",
  5: "NOT_FOUND",
  7: "PERMISSION_DENIED",
  12: "UNIMPLEMENTED",
  13: "INTERNAL",
  16: "UNAUTHENTICATED",
};

/** PERMISSION_DENIED -- the caller is below owner/admin. */
export const CODE_PERMISSION_DENIED = 7;
/** UNAUTHENTICATED -- the stream carries no resolvable actor. */
export const CODE_UNAUTHENTICATED = 16;
/** NOT_FOUND -- no such user, token, or node token. */
export const CODE_NOT_FOUND = 5;
/** INVALID_ARGUMENT -- the request was understood and is not valid. */
export const CODE_INVALID_ARGUMENT = 3;
/** UNIMPLEMENTED -- this node has no identity-admin service wired. */
export const CODE_UNIMPLEMENTED = 12;

/**
 * A refused or failed identity-admin call.
 *
 * `code` lets a console tell "you are not allowed" (CODE_PERMISSION_DENIED)
 * apart from "that row is gone" (CODE_NOT_FOUND) and from a genuine failure,
 * without string-matching a message. `auditEventId` is the event the attempt
 * wrote -- a denial is audited, so this is populated on a refusal.
 */
export class IdentityAdminError extends Error {
  readonly code: number;
  readonly codeName: string;
  readonly auditEventId: string;

  constructor(verb: string, code: number, message: string, auditEventId: string) {
    const name = GRPC_CODE_NAMES[code] ?? String(code);
    super(`identity admin: ${verb}: ${name}: ${message || "(no message)"}`);
    this.name = "IdentityAdminError";
    this.code = code;
    this.codeName = name;
    this.auditEventId = auditEventId;
  }

  /** True when the refusal was the role gate, not a failure. */
  get isPermissionDenied(): boolean {
    return this.code === CODE_PERMISSION_DENIED;
  }
}

/** What a successful write reports back. */
export interface AdminWriteResult {
  /** One line describing the change, for a status line. */
  message: string;
  /** The v1:identity:auditEvent this write recorded. */
  auditEventId: string;
}

/**
 * What `issueEnrolmentLink` reports back.
 *
 * `url` is a CREDENTIAL. It is the only value this surface returns that is
 * one, it exists nowhere else (the server persisted only its SHA-256 hash),
 * and no later call can retrieve it. Show it once, let the operator copy it,
 * and hold it nowhere else -- not in storage, not in a URL of your own, not in
 * a row.
 */
export interface EnrolmentLinkResult extends AdminWriteResult {
  url: string;
}

/**
 * What `rotateRecoveryKey` reports back.
 *
 * `key` is a CREDENTIAL, and the highest-value one this surface returns: it
 * authorizes registering a passkey AS THE CLUSTER OWNER. It exists nowhere
 * else (the server persisted only its SHA-256 hash) and no later call can
 * retrieve it. Show it once, let the operator copy it somewhere the cluster is
 * not, and hold it nowhere else.
 */
export interface RecoveryKeyResult extends AdminWriteResult {
  key: string;
}

/**
 * What `issueUserInvitation` reports back.
 *
 * `url` is a CREDENTIAL, for the same reason `EnrolmentLinkResult.url` is: it
 * exists nowhere else (the server persisted only its SHA-256 hash) and no
 * later call can retrieve it. Show it once, let the operator copy it, and hold
 * it nowhere else.
 *
 * `registrationMode` is what the cluster's policy MEANT for this call, so a
 * surface can say what the link is for rather than guessing. Under `open` an
 * invitation is a convenience -- the recipient could have registered unaided --
 * and telling an operator that is the difference between a link they
 * understand and one they misread as a gate.
 */
export interface UserInvitationResult extends AdminWriteResult {
  url: string;
  registrationMode: string;
  /**
   * Whether the invitation email reached the mail provider (memql#4584).
   *
   * Read WITH `emailError`, never alone. The three states a surface must be
   * able to tell apart:
   *
   *   emailSent true                    delivered
   *   false, emailError empty           no mail wired on this cluster; the
   *                                     link is the only delivery mechanism
   *   false, emailError set             a send was attempted and failed
   *
   * The middle one is a configuration statement and the last is an incident.
   * Showing both as "not sent" is what let an invitation look delivered when
   * nothing had been sent at all.
   */
  emailSent: boolean;
  /** Why delivery failed; empty when it did not fail. See `emailSent`. */
  emailError: string;
}

export interface IdentityAdminCallOptions {
  signal?: AbortSignal;
}

/**
 * The account an invitation's recipient joins and the role it gives them there
 * (client approval, steps 2 and 4).
 *
 * `accountId` is `self` for the primary account or a client account's id.
 * `accountRole` is owner, developer, admin, member or viewer. Every role but
 * owner must rank strictly below the inviter's own role in that account, so
 * only its Owner invites a Developer; on the primary account it must be the
 * role the invitation's cluster role means. "owner" invites a new owner for a
 * client account, which only the cluster's primary owner may send, for an
 * address that belongs to nobody here yet, one pending at a time; the change
 * takes effect when they accept. The server decides all of this: a surface
 * offering the choices is guidance, not the check.
 */
export interface InvitationAccount {
  accountId: string;
  accountRole: string;
}

/** The directory fields an admin may set on a person. */
export type UserProfileEdit = IdentityAdminUserProfilePayload;

/** The editable slice of the cluster's runtime settings. */
export type ClusterSettingsEdit = IdentityAdminClusterSettingsPayload;

/**
 * A thin typed client over the bridged identity-admin surface.
 *
 * Construct it from a Dispatcher (the one Connection exposes) and call the
 * method you want; each sends a single IdentityAdminMsg and awaits its
 * correlated IdentityAdminResult.
 *
 * NOT here, deliberately: the READS. People, audit events, tokens and cluster
 * settings are ordinary rows behind ordinary named queries that carry their
 * own `requiresOwnerOrAdmin` conjunct -- reading them through a second,
 * divergent path would fork the contract for no gain. This client is the
 * writes and nothing else.
 */
export class IdentityAdminClient {
  async roleTest(operation: "start" | "end" | "list", input: { role?: string; sessionId?: string } = {}, opts: IdentityAdminCallOptions = {}) {
    const { result, raw } = await this.callRaw("role testing", { roleTest: { operation, ...input } }, opts);
    // `list` carries the roles THIS operator may test now, decided by the
    // server as it decides a start: a client offers exactly these.
    const roles = (raw.roleTestRoles ?? []).map((r) => ({ role: r.role ?? "", name: r.name ?? "", accountId: r.accountId ?? "", organization: r.organization ?? "" }));
    return { ...result, token: raw.roleTestToken ?? "", sessions: raw.roleTestSessions ?? [], roles };
  }

  /**
   * Review a pending request through the server's serialized, audited gate.
   *
   * `account` names the account an approval places the person in and the role
   * it gives them there (InvitationAccount), judged exactly as an invitation's
   * is. It goes last so every existing call compiles unchanged. An approval
   * must name one, as every invitation names its account: the server refuses
   * an approval that names none (`account_required`) and the request stays
   * pending. A rejection needs none.
   */
  async reviewAccessRequest(requestId: string, decision: "approve" | "reject", role = "", note = "", opts: IdentityAdminCallOptions = {}, account?: InvitationAccount): Promise<AdminWriteResult & { url: string; emailSent: boolean; emailError: string }> {
    requireArg("reviewing an access request", "requestId", requestId);
    const { result, raw } = await this.callRaw("reviewing an access request", { reviewAccessRequest: { requestId, decision, role, note, ...(account ? { accountId: account.accountId, accountRole: account.accountRole } : {}) } }, opts);
    return { ...result, url: raw.invitationUrl ?? "", emailSent: raw.invitationEmailSent === true, emailError: raw.invitationEmailError ?? "" };
  }
  constructor(private readonly dispatcher: Dispatcher) {
    if (!dispatcher) throw new Error("IdentityAdminClient: dispatcher is required");
  }

  /**
   * Set a person's directory fields.
   *
   * Every field is applied, empty ones included: the underlying write is a
   * shallow merge, so send the whole edit rather than a partial one. When
   * `displayName` is blank the server derives one from first + last name.
   */
  async updateUserProfile(
    edit: UserProfileEdit,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("updateUserProfile", "userId", edit.userId);
    return this.call("editing a profile", { updateUserProfile: edit }, opts);
  }

  /** Change a person's cluster-wide role. */
  async setUserRole(
    userId: string,
    role: string,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("setUserRole", "userId", userId);
    requireArg("setUserRole", "role", role);
    return this.call("changing a role", { setUserRole: { userId, role } }, opts);
  }

  /**
   * Suspend or reinstate a person. One call for both, because they are one
   * decision with two values.
   */
  async setUserSuspended(
    userId: string,
    suspended: boolean,
    reason = "",
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("setUserSuspended", "userId", userId);
    return this.call(
      suspended ? "suspending an account" : "reinstating an account",
      { setUserSuspended: { userId, suspended, reason } },
      opts,
    );
  }

  /** Revoke anyone's personal access token. */
  async revokePersonalAccessToken(
    identityId: string,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("revokePersonalAccessToken", "identityId", identityId);
    return this.call("revoking a personal access token", { revokeUserToken: { identityId } }, opts);
  }

  /** Revoke a node's bootstrap credential. */
  async revokeNodeToken(
    identityId: string,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("revokeNodeToken", "identityId", identityId);
    return this.call("revoking a node token", { revokeNodeToken: { identityId } }, opts);
  }

  /**
   * Edit the cluster's runtime settings.
   *
   * Only the fields on ClusterSettingsEdit are written; everything else on the
   * row (the cluster domain, the bootstrap stamp) inherits. TTLs are seconds
   * -- days for the invitation one -- and 0 means "use the boot default".
   */
  async updateClusterSettings(
    settings: ClusterSettingsEdit,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("updateClusterSettings", "registrationMode", settings.registrationMode);
    requireArg("updateClusterSettings", "internalDefaultRole", settings.internalDefaultRole);
    return this.call("editing cluster settings", { updateClusterSettings: settings }, opts);
  }

  /**
   * Mint a single-use enrolment link for another person.
   *
   * This is how somebody gets their FIRST credential when there is no mailbox
   * in the loop: the link authorizes exactly one action -- register a passkey
   * as the named user -- and nothing else. It is spent the moment that
   * registration succeeds.
   *
   * `ttlSeconds` of 0 takes the server's 15-minute default; a larger value is
   * clamped down to the server's ceiling rather than refused.
   *
   * The returned `url` is shown ONCE. See EnrolmentLinkResult.
   */
  async issueEnrolmentLink(
    userId: string,
    ttlSeconds = 0,
    opts: IdentityAdminCallOptions = {},
  ): Promise<EnrolmentLinkResult> {
    requireArg("issueEnrolmentLink", "userId", userId);
    const { result, raw } = await this.callRaw(
      "issuing an enrolment link",
      { issueEnrolmentLink: { userId, ttlSeconds } },
      opts,
    );
    const url = raw.enrolmentUrl ?? "";
    if (url === "") {
      // A success with no link is not a success. Reporting it as one would
      // leave a live enrolment token in the cluster that nobody can use and
      // nobody knows exists.
      throw new IdentityAdminError(
        "issuing an enrolment link",
        13,
        "the server reported success but returned no link",
        result.auditEventId,
      );
    }
    return { ...result, url };
  }

  /**
   * Invite somebody to this cluster: mint a user-targeted invitation and
   * return the link ONCE (memql#4270).
   *
   * The registration mode is applied SERVER-SIDE and can refuse this call --
   * under `domain_restricted` an address outside the allowlist is refused,
   * because a link the recipient cannot redeem is worse than a refusal. A
   * surface may render the mode as guidance; it must not treat its own reading
   * of the mode as the check.
   *
   * An inviter cannot grant above their own role. `role` empty is viewer on a
   * client account; an invitation into the primary account names one, since
   * the role there is what it means.
   *
   * `account` names the account the recipient joins and the role it gives
   * them there (InvitationAccount). Every invitation names its account: here,
   * or by carrying that account's own group (`acct-<id>`) in `groupIds`, from
   * which the server reads it. One that does neither is refused
   * (`account_required`). An empty `accountRole` takes the least the account
   * gives: viewer on a client account, and on the primary account the role
   * `role` means there.
   *
   * The returned `url` is shown ONCE. See UserInvitationResult.
   */
  async issueUserInvitation(
    email: string,
    role = "",
    ttlSeconds = 0,
    groupIds: readonly string[] = [],
    opts: IdentityAdminCallOptions = {},
    account?: InvitationAccount,
  ): Promise<UserInvitationResult> {
    requireArg("issuing an invitation", "email", email);
    const { result, raw } = await this.callRaw(
      "issuing an invitation",
      {
        issueUserInvitation: {
          email,
          role,
          ttlSeconds,
          // THE GROUPS THE PERSON JOINS ON ACCEPTANCE (epic memql#5165,
          // section G). Sent only when there are some: the field is repeated,
          // and an empty list on every ordinary invitation is a wire field
          // that says nothing. Every id is validated at issue -- an active
          // group, and the invitee's role strictly below the inviter's -- so
          // an invitation cannot place somebody where the inviter could not
          // have placed them by hand.
          ...(groupIds.length > 0 ? { groupIds: [...groupIds] } : {}),
          // THE ACCOUNT AND THE ROLE IN IT (client approval, steps 2 and 4).
          // Sent only when the caller names an account, so every call that
          // names none sends what it sent before the fields existed.
          ...(account ? { accountId: account.accountId, accountRole: account.accountRole } : {}),
        },
      },
      opts,
    );
    const url = raw.invitationUrl ?? "";
    if (url === "") {
      // A success with no link is not a success -- it would leave a live
      // invitation in the cluster that nobody can use and nobody knows exists.
      // Same reasoning as issueEnrolmentLink.
      throw new IdentityAdminError(
        "issuing an invitation",
        13,
        "the server reported success but returned no link",
        result.auditEventId,
      );
    }
    return {
      ...result,
      url,
      registrationMode: raw.registrationMode ?? "",
      emailSent: raw.invitationEmailSent ?? false,
      emailError: raw.invitationEmailError ?? "",
    };
  }

  /**
   * Revoke an unaccepted invitation -- the undo for a link sent to the wrong
   * address (memql#4270).
   *
   * A SOFT cancel: the row stays as audit history and its token hash stays
   * taken, because revoking does not make the holder forget the token they
   * were sent.
   */
  async revokeUserInvitation(
    invitationId: string,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("revoking an invitation", "invitationId", invitationId);
    const { result } = await this.callRaw(
      "revoking an invitation",
      { revokeUserInvitation: { invitationId } },
      opts,
    );
    return result;
  }

  /**
   * Put a person's sign-in policy back to `any` -- the rescue path for
   * somebody who chose `passkey_only` and then lost their passkey
   * (memql#4304).
   *
   * ONE DIRECTION, and the absence of a policy argument is the reason. An
   * admin can turn sign-in links back ON for another person; there is
   * deliberately no call that turns them OFF for another person, because that
   * would lock a colleague out of their own account in a single request.
   * Turning them off is self-service and requires the person's own active
   * passkey (`setSignInPolicy`, on the self surface).
   *
   * A surface that offers this should render it only for a target actually on
   * `passkey_only`: resetting a policy that is already `any` is a no-op the
   * server audits, and a control that is always available teaches nobody what
   * it is for.
   *
   * Audited as `sign_in_policy_reset_by_admin`.
   */
  async resetSignInPolicy(
    userId: string,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("resetSignInPolicy", "userId", userId);
    return this.call("resetting a sign-in policy", { resetSignInPolicy: { userId } }, opts);
  }

  /**
   * Rotate the cluster's owner recovery key: mint a replacement, retire the
   * current one, and return the new key ONCE.
   *
   * The recovery key is the break-glass credential -- it registers a passkey as
   * the cluster owner, and ONLY while that owner has no working way to sign in.
   * Rotate it when the value was lost, never claimed, or is suspected leaked.
   *
   * `userId` may be omitted when the cluster has exactly one owner.
   *
   * The returned `key` is shown ONCE. See RecoveryKeyResult.
   */
  async rotateRecoveryKey(
    userId = "",
    opts: IdentityAdminCallOptions = {},
  ): Promise<RecoveryKeyResult> {
    const { result, raw } = await this.callRaw(
      "rotating the recovery key",
      { rotateRecoveryKey: userId === "" ? {} : { userId } },
      opts,
    );
    const key = raw.recoveryKey ?? "";
    if (key === "") {
      // A success with no key is not a success: it would leave a live
      // break-glass credential in the cluster that nobody holds, which is a
      // recovery route that will not work when it is reached for.
      throw new IdentityAdminError(
        "rotating the recovery key",
        13,
        "the server reported success but returned no recovery key",
        result.auditEventId,
      );
    }
    return { ...result, key };
  }

  /** Kill an unused enrolment link before it expires. */
  async revokeEnrolmentLink(
    enrolmentTokenId: string,
    opts: IdentityAdminCallOptions = {},
  ): Promise<AdminWriteResult> {
    requireArg("revokeEnrolmentLink", "enrolmentTokenId", enrolmentTokenId);
    return this.call("revoking an enrolment link", { revokeEnrolmentLink: { enrolmentTokenId } }, opts);
  }

  // call sends one bridged request and unwraps its reply, turning a carried
  // gRPC code into a thrown IdentityAdminError. `verb` only labels the error.
  private async call(
    verb: string,
    request: IdentityAdminRequestPayload,
    opts: IdentityAdminCallOptions,
  ): Promise<AdminWriteResult> {
    const { result } = await this.callRaw(verb, request, opts);
    return result;
  }

  // callRaw is call() plus the untouched reply payload, for the one operation
  // whose product is a field call() deliberately does not model.
  private async callRaw(
    verb: string,
    request: IdentityAdminRequestPayload,
    opts: IdentityAdminCallOptions,
  ): Promise<{ result: AdminWriteResult; raw: IdentityAdminResultPayload }> {
    const requestId = newShortId();
    const reply = await this.dispatcher.sendAndWait(
      { identityAdmin: { requestId, ...request } },
      opts.signal,
    );
    const payload = readServerPayload(reply);
    if (payload?.kind === "queryError") {
      throw new IdentityAdminError(verb, 13, payload.value.error?.message ?? "", "");
    }
    if (payload?.kind !== "identityAdminResult") {
      throw new IdentityAdminError(verb, 13, "unexpected reply envelope", "");
    }
    const res: IdentityAdminResultPayload = payload.value;
    // protojson omits zero values, so an absent code is 0 (OK) and an absent
    // `ok` is false. Trusting `ok` alone would read a malformed reply as
    // success, so a non-zero code is authoritative.
    const code = res.errorCode ?? 0;
    if (code !== 0 || res.ok !== true) {
      throw new IdentityAdminError(verb, code, res.errorMessage ?? "", res.auditEventId ?? "");
    }
    return {
      result: { message: res.message ?? "Done.", auditEventId: res.auditEventId ?? "" },
      raw: res,
    };
  }
}

function requireArg(method: string, name: string, value: string): void {
  if (!value) throw new Error(`${method}: ${name} is required`);
}
