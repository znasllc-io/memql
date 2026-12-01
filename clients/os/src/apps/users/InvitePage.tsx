import { UserPlus } from "lucide-react";
import { InvitationDelivery } from "./InvitationDelivery";
import { Wizard } from "../../kit/Wizard";
import { useEffect, useMemo, useState } from "react";
import type { UserInvitationResult } from "@znasllc-io/memql-sdk-core/identityadmin";

import {
  Chip,
  Fact,
  Facts,
  Head,
  Input,
  Notice,
  Panel,
  RoleSelect,
  Subhead,
  accountRoleChoices,
  formatMoment,
  roleRungOf,
  useNow,
  type Stop,
} from "../../kit";
import { roleDisplayName } from "../../kit/RankMark";
import { ActionBar, type Act } from "../../kit/ActionBar";
import { AccountPicker } from "../accounts/AccountPicker";
import { accountName, type AccountRow } from "../accounts/rows";
import { useAccountAccess } from "../accounts/useAccountAccess";
import { rolesTheReviewerMayGive } from "./AccessRequestsSection";
import type { UsersActions } from "./actions";
import {
  EMPTY_INVITE,
  domainMatch,
  groupsForAccount,
  inviteIsAnswered,
  isPrimaryAccount,
  stopForRefusal,
  type InviteDraft,
} from "./invite";
import { GroupPicker, RoleLadderPicker } from "./pickers";
import { RefusalLine } from "./PersonPage";
import { daysLeft } from "./roster";
import type { GroupRow, InvitationRow } from "./rows";
import type { AssignContext } from "./assign";
import { ladderSentence, mayAssign, rungRefusal, rungSentence } from "./assign";
import { ladderDescending, type RoleCatalog } from "./useRoles";

// INVITING SOMEBODY, as a rail, and the page it becomes.
//
// ===========================================================================
// FIVE STOPS, IN THE ORDER THE ANSWERS DEPEND ON EACH OTHER
// ===========================================================================
// Who (the address) suggests which client this person is joining, because the
// domain is matched against the clients that have PROVEN theirs and asked for
// arrivals to be placed. That prefills Account, which every invitation names
// (client approval design, step 4, D3; Task E1) and which decides Role: on the
// primary account the cluster's own ladder, since a person's role there IS
// their cluster role; on a client account the roles below the inviter's own
// role in it, read from that account's roster, with the cluster role viewer
// unless one of that account's own roles is chosen. Groups then offers that
// account's groups and the groups of no account, since a group of another
// account would place the person there too.
//
// A choice a later change of account no longer allows is not a choice: the
// rail reads it as unanswered rather than rewriting it (the access-request
// review does the same, AccessRequestsSection.tsx). The server decides every
// one of them again, and a refusal lands on the stop that owns the value.
//
// Review offers "Send invitation" once the steps are answered. A wizard
// with a permanently-present primary
// action is a form with a decoration down its left edge.

/** The stop a refusal lands on, by its index in the rail. */
const STOP_INDEX = { who: 0, account: 1, role: 2, groups: 3 } as const;
const REVIEW = 4;

export function InvitePage({
  invitationId,
  invitation,
  groups,
  accounts,
  catalog,
  actions,
  viewerRole,
  onBack,
  onIssued,
}: {
  /** Non-empty when this is the invited person's page rather than the rail. */
  invitationId: string;
  /** The row, when the list opened one. Absent right after issuing. */
  invitation?: InvitationRow | null;
  groups: readonly GroupRow[];
  accounts: readonly AccountRow[];
  catalog: RoleCatalog;
  actions: UsersActions;
  viewerRole: string;
  onBack: () => void;
  onIssued: (invitationId: string) => void;
}) {
  const [open, setOpen] = useState(0);
  const [furthest, setFurthest] = useState(0);
  function go(index: number) { setOpen(index); setFurthest(held => Math.max(held, index)); }
  const [draft, setDraft] = useState<InviteDraft>(EMPTY_INVITE);
  const [issued, setIssued] = useState<UserInvitationResult | null>(null);
  const now = useNow(60_000);
  useEffect(() => {
    if (!actions.refusal) return;
    go(STOP_INDEX[stopForRefusal(actions.refusal.code ?? "", actions.refusal.detail)]);
  }, [actions.refusal]);

  const match = useMemo(() => domainMatch(draft.email, accounts), [draft.email, accounts]);

  // THE MATCH ANSWERS THE ACCOUNT STOP, ONCE. It prefills rather than pins: a
  // person who chooses another account has said something, and a prefill that
  // reapplied itself would argue with them.
  useEffect(() => {
    if (match === null || draft.accountTouched) return;
    setDraft((held) => (held.accountId === match.id ? held : { ...held, accountId: match.id }));
  }, [match, draft.accountTouched]);

  const primary = isPrimaryAccount(draft.accountId);
  // The roster of the client account chosen: the role it gives the person
  // inviting, which bounds the roles they may give there. The primary
  // account's roles follow the cluster's ladder, so it reads none.
  const access = useAccountAccess(primary ? "" : draft.accountId);
  const ladder = useMemo(() => ladderDescending(catalog.roles), [catalog.roles]);
  // The primary account is given the cluster's own roles. A role scoped to a
  // client is that client's: it is given on that client's account.
  const clusterLadder = useMemo(() => ladder.filter((rung) => rung.accountId === ""), [ladder]);
  const accountsOwnRoles = useMemo(
    () => (primary || draft.accountId === "" ? [] : ladder.filter((rung) => rung.accountId === draft.accountId && rung.active)),
    [ladder, primary, draft.accountId],
  );
  const viewerRung = roleRungOf(viewerRole);
  const assignContext: AssignContext = {
    kind: "invitation",
    callerRole: viewerRole,
    callerRank: viewerRung?.rank ?? 0,
    callerIsOwner: (viewerRung?.slug ?? "") === "owner",
    grants: catalog.grants,
    // EMPTY, and that is the invitation's whole difference: there is no
    // principal yet, so there is no current rung to outrank -- and the
    // capability asked for is create-on-admission rather than
    // update-on-principal, so a role may invite people without managing them.
    targetRole: "",
    targetRank: 0,
    targetIsOwner: false,
    // The account this invitation places the person in, which is what decides
    // whether one of its own roles is offered (assign.ts, rule 6).
    targetAccountIds: primary || draft.accountId === "" ? [] : [draft.accountId],
  };

  // What the chosen account lets this person give. Owner is not among them:
  // a new owner is invited from the account's People tab, where the owner
  // change is.
  const givable = useMemo(() => rolesTheReviewerMayGive(access.value).filter((role) => role !== "owner"), [access.value]);
  const clusterRoles = (primary ? clusterLadder : accountsOwnRoles)
    .filter((rung) => mayAssign(rung, assignContext))
    .map((rung) => rung.slug);
  // A choice the chosen account no longer offers is not a choice.
  const chosenRole = clusterRoles.includes(draft.role) ? draft.role : "";
  const chosenAccountRole = !primary && givable.includes(draft.accountRole) ? draft.accountRole : "";
  const effective: InviteDraft = { ...draft, role: chosenRole, accountRole: chosenAccountRole };

  const chosenAccount = accounts.find((a) => a.id === draft.accountId) ?? null;
  const chosenAccountName = chosenAccount ? accountName(chosenAccount) : draft.accountId;
  const offeredGroups = useMemo(() => {
    const offered = groupsForAccount(draft.accountId, groups);
    // A group chosen for another account stays in view, so nothing silently
    // leaves the picker; the server refuses it, and the refusal lands here.
    return [...offered, ...groups.filter((g) => draft.groupIds.includes(g.id) && !offered.includes(g))];
  }, [draft.accountId, draft.groupIds, groups]);
  const roleName = (slug: string) => ladder.find((rung) => rung.slug === slug)?.name || roleDisplayName(slug);

  // ---- the invited person's page -----------------------------------------
  if (issued !== null || invitationId !== "") {
    return (
      <InvitedPersonPage
        result={issued}
        invitation={invitation ?? null}
        groups={groups}
        accounts={accounts}
        actions={actions}
        now={now}
        onBack={onBack}
      />
    );
  }

  // ---- the rail ------------------------------------------------------------
  const refusalStop =
    actions.refusal === null
      ? null
      : stopForRefusal(actions.refusal.code ?? "", actions.refusal.detail);

  const emailAnswered = draft.email.trim() !== "" && draft.email.includes("@");
  const roleAnswer = primary
    ? (chosenRole === "" ? "" : roleName(chosenRole))
    : [chosenAccountRole === "" ? "" : roleDisplayName(chosenAccountRole), chosenRole === "" ? "" : roleName(chosenRole)]
        .filter((part) => part !== "")
        .join(", ");

  const stops: Stop[] = [
    {
      id: "who",
      name: "Who",
      state: draft.email.trim() === "" ? "open" : "done",
      sentence: "Where the invitation goes",
      answer: draft.email.trim(),
      body: (
        <>
          <Input
            id="invite-email"
            label="Email address"
            value={draft.email}
            onChange={(next) => setDraft((held) => ({ ...held, email: next }))}
            placeholder="name@example.com"
          />
          {match === null ? null : (
            <p className="os-caption">
              That address is on {accountName(match)}'s domain, and they take people on it.
              {draft.accountId === match.id ? ` ${accountName(match)} is chosen in Account.` : ""}
            </p>
          )}
          {refusalStop === "who" ? <RefusalLine actions={actions} /> : null}
        </>
      ),
    },
    {
      id: "account",
      name: "Account",
      state: draft.accountId === "" ? "waiting" : "done",
      sentence: "The account they join",
      answer: draft.accountId === "" ? "" : chosenAccountName,
      body: (
        <>
          <AccountPicker
            id="invite-account"
            label="The account they join"
            required
            requiredLabel="Choose an account"
            accounts={[...accounts]}
            value={draft.accountId}
            onChange={(next) => {
              setDraft((held) => ({ ...held, accountId: next, accountTouched: true }));
              go(STOP_INDEX.role);
            }}
          />
          {refusalStop === "account" ? <RefusalLine actions={actions} /> : null}
        </>
      ),
    },
    {
      id: "role",
      name: "Role",
      state: inviteIsAnswered(effective) ? "done" : "waiting",
      sentence: "What they can do there",
      answer: roleAnswer,
      body: (
        <>
          {draft.accountId === "" ? (
            <p className="os-caption">Choose the account first: the roles it gives depend on it.</p>
          ) : primary ? (
            <>
              <RoleLadderPicker
                rungs={clusterLadder}
                value={draft.role}
                onChange={(slug) => { setDraft((held) => ({ ...held, role: slug })); go(STOP_INDEX.groups); }}
                context={assignContext}
                actorRole={viewerRole}
                label="The role this invitation grants"
                placeholder="Choose a role"
              />
              {ladderSentence(clusterLadder.map((rung) => rungRefusal(rung, assignContext))) === "" ? null : (
                <p className="os-caption">
                  {ladderSentence(clusterLadder.map((rung) => rungRefusal(rung, assignContext)))}
                </p>
              )}
            </>
          ) : access.error !== "" ? (
            <Notice tone="warn" sentence="What you can give in this account could not be read." detail={access.error} />
          ) : access.value === null ? (
            <p className="os-caption">Reading what you can give in this account.</p>
          ) : givable.length === 0 ? (
            <Notice tone="info" sentence="You cannot invite anyone into this account." />
          ) : (
            <>
              <RoleSelect
                label="Role in the account"
                placeholder="Choose a role"
                value={chosenAccountRole}
                options={accountRoleChoices.map((choice) => ({
                  ...choice,
                  disabled: !givable.includes(choice.value),
                  reason: givable.includes(choice.value) ? undefined : "At or above your own role in this account.",
                }))}
                onChange={(next) => {
                  setDraft((held) => ({ ...held, accountRole: next }));
                  // One choice is answered by choosing; a second (the
                  // account's own roles) waits for Next.
                  if (accountsOwnRoles.length === 0) go(STOP_INDEX.groups);
                }}
              />
              {accountsOwnRoles.length === 0 ? null : (
                <RoleSelect
                  label="Cluster role"
                  value={chosenRole === "" ? "viewer" : chosenRole}
                  options={[
                    { value: "viewer", label: roleDisplayName("viewer") },
                    ...accountsOwnRoles.map((rung) => ({
                      value: rung.slug,
                      label: rung.name,
                      disabled: !mayAssign(rung, assignContext),
                      reason: rungSentence(rungRefusal(rung, assignContext)) || undefined,
                    })),
                  ]}
                  onChange={(next) => setDraft((held) => ({ ...held, role: next === "viewer" ? "" : next }))}
                />
              )}
            </>
          )}
          {refusalStop === "role" ? <RefusalLine actions={actions} /> : null}
        </>
      ),
    },
    {
      id: "groups",
      name: "Groups",
      state: draft.groupIds.length > 0 ? "done" : "waiting",
      sentence: "Groups they join besides the account",
      answer:
        draft.groupIds.length === 0
          ? ""
          : groups
              .filter((g) => draft.groupIds.includes(g.id))
              .map((g) => g.name)
              .join(", "),
      body: (
        <>
          <GroupPicker
            groups={offeredGroups}
            selected={draft.groupIds}
            onChange={(next) => setDraft((held) => ({ ...held, groupIds: next, groupsTouched: true }))}
            label="Groups to join on acceptance"
            accountNameOf={(accountId) => {
              const found = accounts.find((a) => a.id === accountId);
              return found ? accountName(found) : "";
            }}
          />
          {refusalStop === "groups" ? <RefusalLine actions={actions} /> : null}
        </>
      ),
    },
  ];

  const answered = inviteIsAnswered(effective);
  const busy = actions.busyKey === `invite:${draft.email.trim()}`;
  const acts: Act[] = answered
    ? [
        {
          label: "Send invitation",
          tone: "primary",
          busy,
          onAct: () => {
            void actions
              .issueInvitation(draft.email.trim(), primary ? chosenRole : chosenRole || "viewer", draft.groupIds, {
                accountId: draft.accountId,
                // On the primary account the server reads the role there from
                // the cluster role, so none is named; a client account's is the
                // one chosen.
                accountRole: primary ? "" : chosenAccountRole,
              })
              .then((result) => {
                if (result === null) return;
                setIssued(result);
                onIssued(draft.email.trim());
              });
          },
        },
      ]
    : [];

  stops.push({
    id: "review",
    name: "Review",
    sentence: "Check, then send",
    state: "ahead",
    body: (
      <Facts>
        <Fact label="Invite" value={draft.email.trim()} />
        <Fact label="Account" value={chosenAccountName} />
        <Fact label="Role" value={primary ? roleName(chosenRole) : roleDisplayName(chosenAccountRole)} />
        {!primary && chosenRole !== "" ? <Fact label="Cluster role" value={roleName(chosenRole)} /> : null}
        <Fact label="Groups" value={groups.filter((group) => draft.groupIds.includes(group.id)).map((group) => group.name).join(", ") || "None"} />
      </Facts>
    ),
  });
  // Next is offered once the open stop is answered: the address, then the
  // account, then the role. Groups need no answer.
  const readyAt = [emailAnswered, emailAnswered && draft.accountId !== "", answered, answered];
  const footer: Act[] = busy ? [] : [{ label: "Cancel", text: true, onAct: onBack }];
  if (open === REVIEW) footer.push(...acts);
  else if (!busy && readyAt[open]) footer.push({ label: "Next", tone: "primary", onAct: () => go(open + 1) });
  return <Wizard icon={<UserPlus size={20} aria-hidden />} title="Invite somebody" label="What this invitation says" back={{ label: "People", onSelect: onBack }} steps={stops.map((stop, index) => ({ ...stop, state: index === open ? "open" : index < open ? "done" : index <= furthest ? "waiting" : "ahead" }))} open={stops[open]!.id} onOpen={id => { const index = stops.findIndex(stop => stop.id === id); if (!busy && index >= 0 && index <= furthest) setOpen(index); }} status={{ word: busy ? "Sending invitation" : open === REVIEW ? "Ready to send" : stops[open]!.name, tone: busy ? "busy" : "none" }} acts={footer} notices={actions.refusal && refusalStop !== stops[open]?.id ? <RefusalLine actions={actions} /> : null} />;

}

/**
 * The person who has been invited and has not arrived.
 *
 * The rail BECOMES this on success, with the link in a Notice: the link is a
 * CREDENTIAL and this is the only time it exists -- the cluster kept only its
 * hash -- so it is shown once, copyable, and held in state that dies with the
 * view.
 */
function InvitedPersonPage({
  result,
  invitation,
  groups,
  accounts,
  actions,
  now,
  onBack,
}: {
  result: UserInvitationResult | null;
  invitation: InvitationRow | null;
  groups: readonly GroupRow[];
  accounts: readonly AccountRow[];
  actions: UsersActions;
  now: Date;
  onBack: () => void;
}) {
  const email = invitation?.inviteeEmail ?? "";
  const role = invitation?.inviteeRole ?? "";
  const joined = groups.filter((g) => invitation?.groupIds.includes(g.id));
  const accountId = invitation?.accountId ?? "";
  const account = accounts.find((a) => a.id === accountId);
  const acts: Act[] = invitation
    ? [
        {
          label: "Revoke",
          tone: "danger",
          onAct: () => void actions.revokeInvitation(invitation.id).then((ok) => ok && onBack()),
        },
        {
          label: "Resend",
          // The fresh invitation names the account and the role the stale one
          // names (client approval, Task E1). One issued before invitations
          // named an account names none, and the server reads it from the
          // account's own group it carries, or refuses it.
          onAct: () =>
            void actions.resendInvitation(
              invitation.id,
              invitation.inviteeEmail,
              invitation.inviteeRole,
              invitation.groupIds,
              invitation.accountId === "" ? undefined : { accountId: invitation.accountId, accountRole: invitation.accountRole },
            ),
        },
      ]
    : [];

  return (
    <div className="os-action-pane">
      <div className="os-action-body os-app-stack">
        <Head navigationKey={"invitation-sent"} title={email || "Invited"} meta="Invited" back={{ label: "People", onSelect: onBack }} />

        {result ? <InvitationDelivery result={result} /> : null}

        <Panel label="What this invitation says">
          <Subhead>Invitation</Subhead>
          <Facts>
            <Fact label="Address" value={email} mono />
            {accountId === "" ? null : <Fact label="Account" value={account ? accountName(account) : accountId} />}
            {invitation?.accountRole ? <Fact label="Role in the account" value={roleDisplayName(invitation.accountRole)} /> : null}
            <Fact label="Role" value={role} mono />
            <Fact label="Expires" value={invitation ? daysLeft(invitation, now) : ""} title={invitation?.expiresAt} />
            <Fact label="Invited by" value={invitation?.inviterName ?? ""} />
            <Fact label="Sent" value={invitation ? formatMoment(invitation.createdAt) : ""} />
          </Facts>
          {joined.length === 0 ? (
            <p className="os-caption">They join no groups on acceptance.</p>
          ) : (
            <p className="os-caption">
              They join{" "}
              {joined.map((group) => (
                <Chip key={group.id}>{group.name}</Chip>
              ))}{" "}
              when they accept.
            </p>
          )}
          <RefusalLine actions={actions} />
        </Panel>

      </div>
      <ActionBar state="Invited" tone="paused" acts={acts} />
    </div>
  );
}
