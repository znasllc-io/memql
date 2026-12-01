import { useEffect, useState } from "react";
import { Button, Caption, ChoiceRow, Input, MultiPicker, Notice } from "../../kit";
import { InPlaceAsk } from "../../kit/pressHold";
import { useSessionIfPresent } from "../../chrome/access";
import { useUsersActions } from "../users/actions";
import { InvitationDelivery } from "../users/InvitationDelivery";
import type { UserInvitationResult } from "@znasllc-io/memql-sdk-core/identityadmin";
import { accountRefusalSentence } from "./refusals";
import type { AccountAccess, AccountPerson, OwnerChangePreview } from "./useAccountAccess";

// THE OWNERSHIP SECTION OF A CLIENT ACCOUNT'S PEOPLE TAB (client approval,
// step 2, Task C5). The engine decides who may change an account's owner and to
// whom (component/memql/account_owner_change.go, ownerChangeRefusal); this
// screen offers what the reader's roster says they may, shows what the change
// will send before it is confirmed, and carries the engine's refusal in words.
//
// WHO SEES WHICH CHOICE (the roster's flags, never the role; DESIGN rule 12:
// a control the engine would refuse is absent, not disabled):
//   - canTransfer shows the control. The account's own owner gets "A member".
//   - canReplaceOwner (the primary owner) also gets "Invite a new owner", by
//     email, unless an owner invitation is already waiting (the engine allows
//     one at a time; the pending one is shown with Withdraw instead).
//   - "A member" lists the account's people who are not primary staff and not
//     the owner: the engine refuses a client account's owner who is on the
//     cluster's own staff, so offering one would offer a refusal. On the
//     PRIMARY account that rule does not apply (the cluster's own owner moves),
//     so there everybody but the owner is listed, as before.
//
// THE PREVIEW IS THE ENGINE'S, NOT A COPY OF ITS RULE. Choosing a member asks
// `accountOwnerChangePreview`, which runs the change's own rule over the same
// rows read-only and words each notice the way the mail will read. A refused
// preview shows its sentence and offers no confirm. For an invitation nothing
// is previewed: the notices go when the invitee accepts, so the panel says so
// and shows only whom the invitation goes to.
//
// THE PRIMARY ACCOUNT HAS NO PREVIEW, AND IS HANDED ON DIRECTLY (review R4,
// finding 2). Its owner is the cluster's owner, and its transfer is the
// cluster's own (component/memql/account_access.go, changeAccountAccess): it
// rewrites both people's cluster roles and sends no notice, so the engine
// refuses to preview it (account_owner_change.go,
// errOwnerChangePreviewPrimary). Asking anyway left the confirm unreachable,
// which made the cluster's owner impossible to hand on from the OS, the one
// place that does it. So on the primary account the confirm is offered as
// soon as a person is chosen, stating what moves, as main's direct transfer
// was; a refusal still arrives from the write itself.
//
// WHO "YOU" IS. On a client account the role the account gave the reader is
// Owner only for its owner. On the primary account every cluster owner reads
// Owner (the cluster role is the account role there), and a cluster owner who
// is not the account's owner moves the account's owner, not themselves; so
// there the session says whether the reader is the one becoming a developer.
//
// A WITHDRAWAL IS IDENTITY ADMIN'S, not the roster's: the roster refuses the
// primary owner's withdrawal of an owner invitation from outside the account
// (Task C4), and the Users app's invitation actions call the same
// RevokeUserInvitation. Only the primary owner is offered it.
//
// Tests: test/accounts/ownerChange.test.tsx.

const nameOf = (person: Pick<AccountPerson, "name" | "email">) => person.name || person.email || "Unnamed person";

/** Two user ids name the same person: the session's canonical id against the
 * roster's bare one (identifiers are compared bare, never parsed for meaning). */
function samePerson(a: string | undefined, b: string | undefined): boolean {
  const bare = (id: string | undefined) => (id ?? "").trim().split(":").pop() ?? "";
  return bare(a) !== "" && bare(a) === bare(b);
}

/** Whom the owner change will tell, in one clause. */
function toldSentence(preview: OwnerChangePreview): string {
  if (!preview.notices.length) return "Nobody is emailed.";
  return `${preview.notices.map(notice => notice.name || notice.email).join(" and ")} ${preview.notices.length === 1 ? "is" : "are"} told by email.`;
}

export function AccountOwnerChange({ accountId, data, previewOwnerChange, change, refresh, reload, busy, invited, onInvited }: {
  accountId: string;
  data: AccountAccess;
  previewOwnerChange: (userId: string) => Promise<OwnerChangePreview>;
  /** The roster's own write: `accountAccessUpdate`, with the revision it read. */
  change: (args: Record<string, unknown>) => Promise<boolean>;
  refresh: () => Promise<void>;
  reload: () => void;
  busy: boolean;
  /** The invitation just sent, kept by the screen so its link is not lost when the roster is read again. */
  invited: UserInvitationResult | null;
  onInvited: (result: UserInvitationResult | null) => void;
}) {
  const invites = useUsersActions();
  const session = useSessionIfPresent();
  const [open, setOpen] = useState(false), [how, setHow] = useState<"member" | "invite">("member");
  const [chosen, setChosen] = useState<string[]>([]), [email, setEmail] = useState(""), [withdrawing, setWithdrawing] = useState(false);
  const [preview, setPreview] = useState<{ userId: string; state: "loading" | "done" | "failed"; value?: OwnerChangePreview; error?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);

  const pendingInvite = (data.invitations ?? []).find(invite => invite.accountRole === "owner");
  const pending = !!pendingInvite || !!data.ownerInvitationPending || invited !== null;
  const mayInvite = !!data.canReplaceOwner && !data.primary && !pending;
  const asMember = how === "member" || !mayInvite;
  const owner = data.people.find(person => person.id === data.ownerUserId);
  const readerIsOwner = data.primary ? samePerson(session?.access?.userId, data.ownerUserId) : data.actorRole === "owner";
  const outgoing = readerIsOwner ? "You become" : `${owner ? nameOf(owner) : "The current owner"} becomes`;
  const candidates = data.people.filter(person => person.id !== data.ownerUserId && (data.primary || !person.primaryStaff));
  const userId = asMember ? chosen[0] ?? "" : "";
  const person = data.people.find(item => item.id === userId);

  useEffect(() => {
    if (!open || !userId || data.primary) { setPreview(null); return; }
    let live = true;
    setPreview({ userId, state: "loading" });
    previewOwnerChange(userId)
      .then(value => { if (live) setPreview({ userId, state: "done", value }); })
      .catch((cause: unknown) => { if (live) setPreview({ userId, state: "failed", error: cause instanceof Error ? cause.message : String(cause) }); });
    return () => { live = false; };
  }, [open, userId, previewOwnerChange, data.revision, data.primary, attempt]);

  const close = () => { setOpen(false); setChosen([]); setEmail(""); setHow("member"); };
  /** The question that hands the account to `target`, answered in place. */
  const confirmTransfer = (target: AccountPerson, question: string) => <InPlaceAsk className="os-owner-ask">
    <Caption>{question}</Caption>
    <div className="os-panel-actions"><Button disabled={busy} onClick={close}>Cancel</Button>
      <Button tone="primary" busy={busy} onClick={() => void change({ operation: "transfer", userId: target.id }).then(saved => { if (saved) close(); })}>{`Make ${nameOf(target)} the owner`}</Button></div>
  </InPlaceAsk>;
  const ready = preview?.userId === userId ? preview : null;

  const sendInvitation = async () => {
    const result = await invites.issueInvitation(email.trim(), "viewer", [`acct-${accountId}`], { accountId, accountRole: "owner" });
    if (!result) return false;
    onInvited(result); close(); void refresh();
    return true;
  };
  const withdraw = async () => {
    if (!pendingInvite) return;
    if (await invites.revokeInvitation(pendingInvite.id)) { setWithdrawing(false); onInvited(null); reload(); }
  };

  return <section aria-label="Ownership" className="os-owner-change">
    {pendingInvite || invited ? <div className="os-owner-pending">
      <Caption>{pendingInvite
        ? `An invitation to be this account's owner is waiting for ${pendingInvite.email}, and expires ${new Date(pendingInvite.expiresAt).toLocaleDateString()}.`
        : "An invitation to be this account's owner was just sent."}
        {data.canReplaceOwner ? "" : " Only the cluster's owner can withdraw it."}</Caption>
      {pendingInvite && data.canReplaceOwner && !withdrawing ? <Button disabled={busy || !!invites.busyKey} ariaLabel={`Withdraw the invitation to ${pendingInvite.email}`} onClick={() => setWithdrawing(true)}>Withdraw</Button> : null}
      {pendingInvite && withdrawing ? <InPlaceAsk className="os-owner-ask">
        <Caption>{`Withdraw the invitation to ${pendingInvite.email}? They will not be able to accept it, and the account's owner does not change.`}</Caption>
        <div className="os-panel-actions"><Button onClick={() => setWithdrawing(false)}>Keep it</Button><Button tone="danger" busyLabel="Withdrawing…" onClick={withdraw}>Withdraw invitation</Button></div>
      </InPlaceAsk> : null}
    </div> : null}
    {invited ? <InvitationDelivery result={invited} /> : null}
    {invites.refusal && !open ? <Notice tone="error" sentence="The invitation could not be changed." detail={invites.refusal.detail} /> : null}
    {!open ? <Button disabled={busy} onClick={() => { invites.clearRefusal(); setOpen(true); }}>Transfer ownership</Button> : <div className="os-owner-panel">
      <Caption>Choose the new owner. The current owner will become a developer.</Caption>
      {mayInvite ? <ChoiceRow label="New owner" value={asMember ? "member" : "invite"} onChange={next => setHow(next === "invite" ? "invite" : "member")}
        options={[{ value: "member", label: "A member" }, { value: "invite", label: "Invite a new owner" }]} /> : null}
      {asMember ? <>
        {candidates.length ? <MultiPicker label="New owner" single choices={candidates.map(item => ({ id: item.id, label: nameOf(item), description: item.email }))} selected={chosen} onChange={setChosen} disabled={busy} />
          : <Caption>{data.primary ? "There is nobody else in this account to hand it to." : "No member can become the owner yet. Primary staff cannot own a client account; add a person from the client first."}</Caption>}
        {userId && person && data.primary ? confirmTransfer(person, `${nameOf(person)} becomes the cluster's owner and the owner of this account. ${outgoing} a developer. Nobody is emailed.`)
        : userId && person ? (!ready || ready.state === "loading" ? <Caption>Reading what this would send…</Caption>
          : ready.state === "failed" ? <Notice tone="error" sentence={accountRefusalSentence(ready.error) || "What this would send could not be read."} detail={ready.error}><Button onClick={() => setAttempt(count => count + 1)}>Try again</Button></Notice>
          : !ready.value?.allowed ? <Notice tone="warn" sentence={accountRefusalSentence(ready.value?.refusal) || "This change is not allowed."} detail={ready.value?.refusal || undefined} />
          : <>
            <div role="list" aria-label="Emails this will send" className="os-owner-notices">
              {ready.value.notices.map((notice, index) => <div role="listitem" className="os-owner-notice" key={`${notice.kind}-${notice.email}-${index}`}>
                <Caption>{`To ${notice.name || notice.email}${notice.name && notice.email ? ` (${notice.email})` : ""}`}</Caption>
                {ready.value!.rendered ? <><strong>{notice.subject}</strong><p className="os-owner-notice-text">{notice.text}</p></> : <Caption>The wording is not available from this node.</Caption>}
              </div>)}
            </div>
            {confirmTransfer(person, `${nameOf(person)} becomes the owner of this account. ${outgoing} a developer. ${toldSentence(ready.value)}`)}
          </>) : null}
        {!userId || !person ? <div className="os-panel-actions"><Button disabled={busy} onClick={close}>Cancel</Button></div> : null}
      </> : <>
        <Input id={`owner-invite-${accountId}`} label="New owner's email" value={email} onChange={setEmail} placeholder="name@example.com" />
        {invites.refusal ? <Notice tone="error" sentence="The invitation could not be created." detail={invites.refusal.detail} /> : null}
        <InPlaceAsk className="os-owner-ask">
          {email.trim() ? <Caption>{`${email.trim()} is invited to own this account. Nothing changes until they accept. When they do, they become the owner, ${readerIsOwner ? "you become" : `${owner ? nameOf(owner) : "the current owner"} becomes`} a developer, and the emails announcing it are sent then, not now.`}</Caption> : null}
          <div className="os-panel-actions"><Button disabled={!!invites.busyKey} onClick={close}>Cancel</Button>
            {email.trim() ? <Button tone="primary" busyLabel="Inviting…" onClick={sendInvitation}>{`Invite ${email.trim()}`}</Button> : null}</div>
        </InPlaceAsk>
      </>}
    </div>}
  </section>;
}
