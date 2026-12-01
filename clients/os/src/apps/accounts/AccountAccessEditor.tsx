import { IconButton } from "../../kit/IconButton";
import { useEffect, useState } from "react";
import { Trash2 } from "lucide-react";
import { Button, Caption, ContentSkeleton, Input, MultiPicker, Notice, RoleSelect, RoleTag, accountRoleChoices } from "../../kit";
import { useAccountAccess, type AccountAccess, type AccountPerson } from "./useAccountAccess";
import { accountRefusalSentence } from "./refusals";
import { useUsersActions } from "../users/actions";
import { OS_REGISTRY } from "../registry";
import { InvitationDelivery } from "../users/InvitationDelivery";
import type { UserInvitationResult } from "@znasllc-io/memql-sdk-core/identityadmin";

const rank: Record<string, number> = { owner: 400, developer: 300, admin: 200, member: 100, viewer: 50 };
const nameOf = (person: AccountPerson) => person.name || person.email || "Unnamed person";

/** Whether the reader manages this account's people: the roster's own answer,
 * or, from a node of the previous release that sends none, the role it gave. */
const managesPeople = (data: AccountAccess) => data.canManageMembers ?? (rank[data.actorRole] ?? 0) >= rank.admin!;

/** How a primary person came to be in a client account, in words (the roster's
 * `placedBy`, client approval step 1). The owner's row already says Owner in its
 * role, so it gets no second line (DESIGN rule 7), and a person who is not
 * primary staff carries no `placedBy`. */
export function placedBySentence(person: AccountPerson): string {
  switch (person.placedBy) {
    case "added": return person.placedByName ? `Added by ${person.placedByName}` : "Added";
    case "transfer": return "Stayed when ownership was handed over";
    case "creator": return "Created this account";
    case "boundary": return "Counted or placed when client approval was run";
    default: return "";
  }
}

/** The same account controls are used from Accounts and the canonical group.
 * Owner is a single assignment; transfer is explicit and never a role option.
 *
 * WHAT IT OFFERS IS WHAT THE ENGINE ACCEPTS FROM THIS READER (client approval,
 * step 1). The roster says where the reader stands (inAccount) and what they may
 * do (canManageMembers, seesPeople, canTransfer, assignsApps), and controls the
 * engine would refuse are absent, not disabled (DESIGN rule 12). A primary
 * person outside a client account no longer manages its people (D14): one who
 * can only set its apps sees the apps and one sentence; the primary owner sees
 * its people read-only and hands it to a new owner. */
export function AccountAccessEditor({ accountId, groupId, memberIds, onChanged, onOpenGroup, onAuthority }: {
  accountId: string; groupId?: string; memberIds?: readonly string[]; onChanged?: () => void; onOpenGroup?: (id: string) => void; onAuthority?: (canManage: boolean) => void;
}) {
  const access = useAccountAccess(accountId), invites = useUsersActions();
  const [selected, setSelected] = useState<string[]>([]), [role, setRole] = useState("viewer"), [email, setEmail] = useState("");
  const [transfer, setTransfer] = useState<string[]>([]), [transferring, setTransferring] = useState(false), [editingApps, setEditingApps] = useState<string | null>(null), [apps, setApps] = useState<string[]>([]);
  const [invited, setInvited] = useState<UserInvitationResult | null>(null), [groupName, setGroupName] = useState("");
  const custom = !!groupId && groupId !== `acct-${accountId}`;
  const data = access.value;
  useEffect(() => { onAuthority?.(!!data && managesPeople(data)); }, [data, onAuthority]);
  if (!data) return access.error ? <Notice tone="warn" sentence={accountRefusalSentence(access.error) || "Account access could not be loaded."} detail={access.error}><Button onClick={access.reload}>Try again</Button></Notice> : <ContentSkeleton kind="detail" label="Loading account access" />;
  const actorRank = rank[data.actorRole] ?? 0;
  const manages = managesPeople(data);
  // From a node of the previous release, the role decides, as it did there.
  const seesPeople = data.seesPeople ?? true;
  const canTransfer = data.canTransfer ?? data.actorRole === "owner";
  const inAccount = data.inAccount ?? data.actorRole !== "";
  const options = manages ? accountRoleChoices.filter(option => (rank[option.value] ?? 0) < actorRank) : [];
  const group = data.groups?.find(item => item.id === groupId);
  const currentMembers = group?.userIds ?? memberIds;
  const people = custom ? data.people.filter(person => currentMembers?.includes(person.id)) : data.people;
  const candidates = !manages ? [] : (custom ? data.people.filter(person => !currentMembers?.includes(person.id)) : data.candidates).filter(person => (rank[person.role] ?? 0) < actorRank);
  const availableApps = OS_REGISTRY.apps.filter(app => !["cluster", "concepts", "logs", "setup", "fleet", "accounts", "users", "settings"].includes(app.id)).map(app => ({ id: `app:${app.id}`, label: app.name }));
  // Retain grants to installed/product apps the shell does not ship a tile for.
  for (const app of data.apps) if (!availableApps.some(choice => choice.id === app)) availableApps.push({ id: app, label: app.replace(/^app:/, "") });
  const appChoices = editingApps === "account" ? availableApps : availableApps.filter(choice => data.apps.includes(choice.id));
  const commit = async (args: Record<string, unknown>) => { const saved = await access.change(args); if (saved) onChanged?.(); return saved; };
  return <div className="os-account-access">
    <div className="os-account-access-actions"><Caption>{data.primary ? "Primary account" : "Account roles"}</Caption><Button disabled={access.busy} onClick={access.reload}>Refresh</Button></div>
    {access.error ? <Notice tone="error" sentence={accountRefusalSentence(access.error) || "The change was not saved."} detail={access.error}><Button onClick={access.reload}>Refresh access</Button></Notice> : null}
    {seesPeople ? <section aria-label="Membership">
      {manages ? <MultiPicker label="People" choices={candidates.map(person => ({ id: person.id, label: nameOf(person), description: person.email }))} selected={selected} onChange={setSelected} disabled={access.busy}
        add={{ label: "Add selected people", onClick: () => { void commit({ operation: custom ? "groupMembers" : "members", groupId, userIds: selected, role }).then(saved => { if (saved) setSelected([]); }); } }} /> : null}
      {manages && !custom && selected.length ? <RoleSelect label="Role for selected people" value={role} onChange={setRole} options={options} disabled={access.busy} /> : null}
      <div role="list" aria-label="Account members">
        {people.map(person => { const placed = placedBySentence(person); return <div className="os-account-person" role="listitem" key={person.id}>
          <span className="os-account-person-name"><strong>{nameOf(person)}</strong><Caption>{person.email}</Caption>{placed ? <Caption>{placed}</Caption> : null}</span>
          {manages && !custom && person.role !== "owner" && (rank[person.role] ?? 0) < actorRank ? <RoleSelect label={`Role for ${nameOf(person)}`} value={person.role} options={options} disabled={access.busy} onChange={next => void commit({ operation: "members", userIds: [person.id], role: next })} /> : <RoleTag role={person.role} />}
          <span className="os-account-access-actions">
            {manages && !custom && (rank[person.role] ?? 0) < rank.admin! && (rank[person.role] ?? 0) < actorRank && !data.primary ? <Button disabled={access.busy} onClick={() => { setEditingApps(person.id); setApps(person.apps ?? []); }}>Apps</Button> : null}
            {manages && person.role !== "owner" && (rank[person.role] ?? 0) < actorRank ? <IconButton label={`Remove ${nameOf(person)}`} disabled={access.busy} onClick={() => void commit({ operation: custom ? "groupMembers" : "members", groupId, userIds: [person.id], remove: true })}><Trash2 size={15} aria-hidden /></IconButton> : null}
          </span>
        </div>; })}
      </div>
      {!people.length ? <Caption>No people in this group yet.</Caption> : null}
    </section> : <Caption>{inAccount ? "" : "This account has not added you. "}{data.assignsApps && !custom ? "You can set which apps it may use; its owner or a manager adds people." : "Its owner or a manager adds people."}</Caption>}
    {!data.primary ? <section aria-label="App access"><div className="os-account-access-actions"><strong>Apps</strong><Caption>{data.apps.length ? data.apps.map(app => availableApps.find(choice => choice.id === app)?.label ?? app).join(", ") : "No apps assigned"}</Caption>
      {data.assignsApps && !custom ? <Button disabled={access.busy} onClick={() => { setEditingApps("account"); setApps(data.apps); }}>Edit apps</Button> : null}
      {custom && manages ? <Button disabled={access.busy} onClick={() => { setEditingApps("group"); setApps(group?.apps ?? []); }}>Assign apps to group</Button> : null}
    </div></section> : null}
    {editingApps ? <section aria-label="Choose apps"><MultiPicker label="Apps" choices={appChoices} selected={apps} onChange={setApps} disabled={access.busy} />
      <div className="os-account-access-actions"><Button disabled={access.busy} onClick={() => setEditingApps(null)}>Cancel</Button><Button busy={access.busy} onClick={() => void commit(editingApps === "account" ? { operation: "apps", apps } : editingApps === "group" ? { operation: "groupApps", groupId, apps } : { operation: "members", userIds: [editingApps], role: data.people.find(person => person.id === editingApps)?.role, apps }).then(saved => { if (saved) setEditingApps(null); })}>Save apps</Button></div>
    </section> : null}
    {!custom && manages ? <section aria-label="Invite a person"><Input id={`invite-${accountId}`} label="Invite by email" value={email} onChange={setEmail} placeholder="name@example.com" />
      <div className="os-account-access-actions"><Button busy={!!invites.busyKey} disabled={!email.trim()} onClick={() => void invites.issueInvitation(email.trim(), "viewer", [`acct-${accountId}`]).then(result => { if (result) { setEmail(""); setInvited(result); } })}>Invite</Button><Caption>New people join as viewers. Choose their role after they join.</Caption></div>
      {invited ? <InvitationDelivery result={invited} /> : null}{invites.refusal ? <Notice tone="error" sentence="The invitation could not be created." detail={invites.refusal.detail} /> : null}
    </section> : null}
    {seesPeople && (data.invitations ?? []).some(invite => !custom || invite.groupIds.includes(groupId!)) ? <section aria-label="Invited people"><strong>Invited</strong>
      {(data.invitations ?? []).filter(invite => !custom || invite.groupIds.includes(groupId!)).map(invite => <div className="os-account-access-actions" key={invite.id}><span>{invite.email}</span><Caption>Expires {new Date(invite.expiresAt).toLocaleDateString()}</Caption>{manages ? <Button disabled={access.busy} onClick={() => void commit({ operation: "revokeInvitation", invitationId: invite.id })}>Revoke invitation</Button> : null}</div>)}
    </section> : null}
    {!custom && seesPeople ? <section aria-label="Groups"><strong>Groups</strong>
      {(data.groups ?? []).filter(item => item.kind === "custom").map(item => <div key={item.id} className="os-account-access-actions"><Button onClick={() => onOpenGroup?.(item.id)} disabled={!onOpenGroup}>{item.name}</Button></div>)}
      {manages ? <><Input id={`group-${accountId}`} label="New group" value={groupName} onChange={setGroupName} placeholder="Group name" />
        <Button disabled={!groupName.trim()} busy={access.busy} onClick={() => void commit({ operation: "createGroup", name: groupName.trim() }).then(saved => { if (saved) setGroupName(""); })}>Create group</Button></> : null}
    </section> : null}
    {!custom && canTransfer ? <section aria-label="Ownership">
      {!transferring ? <Button disabled={access.busy} onClick={() => setTransferring(true)}>Transfer ownership</Button> : <>
        <Caption>Choose the new owner. The current owner will become a developer.</Caption>
        <MultiPicker label="New owner" single choices={data.people.filter(person => person.id !== data.ownerUserId).map(person => ({ id: person.id, label: nameOf(person), description: person.email }))} selected={transfer} onChange={setTransfer} disabled={access.busy} />
        <div className="os-account-access-actions"><Button disabled={access.busy} onClick={() => { setTransferring(false); setTransfer([]); }}>Cancel</Button><Button disabled={transfer.length !== 1} busy={access.busy} onClick={() => void commit({ operation: "transfer", userId: transfer[0] }).then(saved => { if (saved) { setTransferring(false); setTransfer([]); } })}>Transfer ownership</Button></div>
      </>}
    </section> : null}
    {access.readAt ? <Caption>Read at {new Date(access.readAt).toLocaleTimeString()}. Refresh to see changes from other managers.</Caption> : null}
  </div>;
}
