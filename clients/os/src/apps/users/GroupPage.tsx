import { AccountAccessEditor } from "../accounts/AccountAccessEditor";
import { useAskActivity } from "../../ask/AskProvider";
import { RecordList, listCount } from "../../kit/RecordRow";
import { useSessionIfPresent } from "../../chrome/access";
import { isClusterStaff } from "../../modules/profile/access";
import { useGroupPeople } from "./useGroupPeople";
import { useOsIfPresent } from "../../chrome/state";
import { holds } from "../../system/roles";
import { useMemo, useState } from "react";
import type { Row } from "@znasllc-io/memql-sdk-core/client";
import { UserRound } from "lucide-react";

import {
  Button,
  FormRow,
  Head,
  Input,
  LiveList,
  Notice,
  Panel,
  RecordRow,
  RoleTag,
  Subhead,
  roleRungOf,
} from "../../kit";
import { ActionBar, type Act } from "../../kit/ActionBar";
import { useLiveView } from "../../live/liveView";
import { AccountChip } from "../accounts/AccountPicker";
import { accountIsArchived, accountName, type AccountRow } from "../accounts/rows";
import { membershipKey, type UsersActions } from "./actions";
import { PeoplePicker } from "./pickers";
import { RefusalLine } from "./PersonPage";
import {
  membershipFromRow,
  originSentence,
  personName,
  type GroupRow,
  type InvitationRow,
  type MembershipRow,
  type PersonRow,
} from "./rows";
import { useMembersOfGroup } from "./useGroups";
import type { RoleCatalog } from "./useRoles";
import { OrganizationApps } from "./OrganizationApps";

// ONE GROUP: who is in it, who is standing in it by rule, and what it grants.
//
// An organization's group also carries what its people may open: the apps its
// allow grants open, set here (OrganizationApps) for whoever manages access,
// while the group is active. An archived group grants nobody anything.

function LegacyGroupPage({
  group,
  people: clusterPeople,
  peopleAvailable = false,
  invitations,
  invitationsAvailable = false,
  accounts,
  catalog,
  actions,
  viewerRole,
  onBack,
  onOpenAccount,
  onOpenPerson,
}: {
  group: GroupRow;
  people: readonly PersonRow[];
  peopleAvailable?: boolean;
  invitations: readonly InvitationRow[];
  invitationsAvailable?: boolean;
  accounts: readonly AccountRow[];
  catalog: RoleCatalog;
  actions: UsersActions;
  viewerRole: string;
  onBack: () => void;
  onOpenAccount: (accountId: string) => void;
  onOpenPerson: (userId: string) => void;
}) {
  const [adding, setAdding] = useState(false);
  const [renaming, setRenaming] = useState(false);
  const [name, setName] = useState(group.name);
  const [description, setDescription] = useState(group.description);

  const members = useMembersOfGroup(group.id);
  const memberRows = useLiveView<Row, MembershipRow>(
    members.source,
    `members:${group.id}`,
    (rows) => rows.map(membershipFromRow).filter((m) => m.id !== "" && m.status === "active"),
  );
  const memberIds = useMemo(
    () => members.snapshot.rows.map((row) => membershipFromRow(row).userId),
    [members.snapshot],
  );

  const os = useOsIfPresent();
  const canUpdate = holds("update", "group");
  const operator = isClusterStaff(useSessionIfPresent()?.access);
  const scopedPeople = useGroupPeople(!operator && canUpdate ? group.id : "", members.snapshot.version);
  const people = operator ? clusterPeople : scopedPeople.people;
  const account = accounts.find((a) => a.id === group.accountId) ?? null;

  // THE STANDING STAFF (epic memql#5165, D6) ARE A RULE, NOT ROWS.
  // Global operator roles are members of every account-kind group by rule,
  // and no query returns those memberships -- so this band is drawn from the
  // ROSTER this window already holds, and it carries no controls: there is
  // nothing to remove, because there is no row to remove.
  const operatorRank = catalog.roles.find((r) => r.slug === "admin")?.rank ?? Number.MAX_SAFE_INTEGER;
  const standing = useMemo(
    () =>
      group.kind !== "account"
        ? []
        : people.filter((person) => {
          const role = catalog.roles.find((r) => r.slug === person.role || r.aliases.includes(person.role));
          return role !== undefined && role.accountId === "" && (roleRungOf(person.role)?.rank ?? -1) >= operatorRank;
        }),
    [people, group.kind, operatorRank, catalog.roles],
  );

  // People invited into this group who have not arrived. They come from the
  // invitations feed, because there is no membership row until they accept.
  const invited = useMemo(
    () => invitations.filter((invite) => invite.groupIds.includes(group.id)),
    [invitations, group.id],
  );

  const archived = group.status === "archived";
  const accountStillActive = account !== null && !accountIsArchived(account);

  const acts: Act[] = [];
  if (!archived && canUpdate) {
    acts.push({ label: renaming ? "Cancel" : "Rename", onAct: () => setRenaming((held) => !held) });
    // ARCHIVE IS ABSENT, NOT DISABLED, for an account-kind group whose client
    // is still active (rule 12, and the engine's own `group_account_active`).
    // That group IS the client's; archiving it alone would leave them with no
    // way for their people to reach their work while still looking configured.
    if (!(group.kind === "account" && accountStillActive)) {
      acts.push({ label: "Archive", tone: "danger", onAct: () => void actions.groupArchive(group.id).then((ok) => ok && onBack()) });
    }
  }

  const askActivity = useAskActivity();
  const memberAction = askActivity?.arguments?.groupId === group.id && askActivity.name?.endsWith(".groupMemberAdd") ? askActivity : null;
  return (
    <div className="os-action-pane" data-os-dividers="none">
      <div className="os-action-body os-app-stack">
        <Head navigationKey={`group:${group.id}`} title={group.name} meta={group.kind === "account" ? "A client's group" : undefined} back={{ label: "Groups", onSelect: onBack }}>

          {account === null ? null : <AccountChip name={accountName(account)} />}
          {archived || !canUpdate ? null : (
            <span data-ask-control={memberAction?.phase} key={memberAction?.id ?? "add-people"}><Button tone="primary" onClick={() => setAdding((held) => !held)}>
              {adding ? "Done" : "Add people"}
            </Button></span>
          )}
        </Head>

        {group.accountId ? (
          <Panel label="Organization access">
            <p className="os-caption">Membership gives access to this organization’s work. Apps and actions must also be granted by a cluster operator. An organization administrator uses a role scoped to this organization, never the cluster Admin role.</p>
            {/* NOT FOR AN ARCHIVED GROUP: it grants nobody anything, and the
                engine will not answer for it (access_unknown_subject), so the
                list would only ever be a warning that it could not be read,
                and Manage app access would open Settings > Access on a group
                it refuses (rule 12: an act that is not legal is absent). */}
            {os && holds("read", "app:settings/access") && !archived ? <OrganizationApps group={group} catalog={catalog} registry={os.registry} /> : null}
            {os && holds("read", "app:settings/access") && !archived ? <Button onClick={() => os.actions.openApp("settings", "access", { groupId: group.id })}>Manage app access</Button> : null}
            {os && holds("create", "role") ? <Button onClick={() => os.actions.openApp("users", "roles", { accountId: group.accountId, createRole: true })}>Create organization role</Button> : null}
          </Panel>
        ) : null}

        {scopedPeople.error ? <Notice tone="warn" sentence="Organization people could not be read." detail={scopedPeople.error}><Button onClick={scopedPeople.reload}>Retry</Button></Notice> : null}

        {adding ? (
          <Panel label="Add people to this group">
            <PeoplePicker
              people={people}
              exclude={memberIds}
              onPick={(userId) => void actions.groupMemberAdd(group.id, userId)}
              label={`Somebody to add to ${group.name}`}
              busyId={people.find((p) => actions.busyKey === membershipKey(group.id, p.id))?.id}
            />
            <RefusalLine actions={actions} />
          </Panel>
        ) : null}

        {renaming ? (
          <Panel label="Rename this group">
            <Input id="group-rename" label="Name" value={name} onChange={setName} />
            <Input id="group-redescribe" label="What it is for" value={description} onChange={setDescription} />
            <Button
              tone="primary"
              busy={actions.busyKey === group.id}
              busyLabel="Saving..."
              onClick={() =>
                void actions.groupUpdate(group.id, name.trim(), description.trim()).then((ok) => {
                  if (ok) setRenaming(false);
                })
              }
            >
              Save
            </Button>
            <RefusalLine actions={actions} />
          </Panel>
        ) : null}

        <Panel label={`Members of ${group.name}`}>
          <Subhead meta={listCount(memberRows?.snapshot)}>Members</Subhead>
          <LiveList<MembershipRow>
            source={memberRows}
            rowId={(m) => m.id}
            fingerprint={(m) => `${m.userId}|${m.status}|${m.origin}`}
            label={`The people in ${group.name}`}
            emptyText="Nobody in this group yet. Add people from the Head."
            renderRow={(membership) => {
              const person = people.find((p) => p.id === membership.userId) ?? null;
              const addedBy = people.find((p) => p.id === membership.addedBy) ?? null;
              return (
                <RecordRow
                  icon={<UserRound size={16} aria-hidden />}
                  name={person ? personName(person) : membership.userId}
                  onOpen={person && operator ? () => onOpenPerson(person.id) : undefined}
                  actions={
                    archived || !canUpdate ? null : (
                      <Button
                        onClick={() => void actions.groupMemberRemove(group.id, membership.userId)}
                        busy={actions.busyKey === membershipKey(group.id, membership.userId)}
                        busyLabel="Removing..."
                        ariaLabel={`Remove ${person ? personName(person) : "this person"} from ${group.name}`}
                      >
                        Remove
                      </Button>
                    )
                  }
                >
                  {person === null ? null : <RoleTag role={person.role} actorRole={viewerRole} />}
                  <span className="os-caption">
                    {originSentence(membership, {
                      addedByName: addedBy ? personName(addedBy) : undefined,
                      domain: account?.domain,
                    })}
                  </span>
                </RecordRow>
              );
            }}
          />

          {invited.length === 0 ? null : (
            <div>
              <Subhead meta={invitationsAvailable ? invited.length : undefined}>Invited</Subhead>
              <RecordList as="ul" label={`People invited into ${group.name}`}>
              {invited.map((invite) => (
                <RecordRow key={invite.id} name={invite.inviteeEmail} state="Invited" stateTitle="They join this group when they accept" />
              ))}
              </RecordList>
            </div>
          )}
        </Panel>

        {standing.length === 0 ? null : (
          <Panel label={`Managed by, for ${group.name}`}>
            <Subhead meta={peopleAvailable && catalog.state === "ready" && !catalog.error ? standing.length : undefined}>Managed by</Subhead>
            <p className="os-caption">Everyone at developer and above, standing.</p>
            <RecordList as="ul" label="Standing members">
              {standing.map((person) => (
                <RecordRow key={person.id} name={personName(person)}>
                  <RoleTag role={person.role} actorRole={viewerRole} />
                </RecordRow>
              ))}
            </RecordList>
          </Panel>
        )}

        {account === null ? null : (
          <Panel label={`The domain of ${accountName(account)}`}>
            <Subhead>Domain</Subhead>
            {/* READ FROM THE ACCOUNTS FEED. The group holds no domain state: the
                rule lives on the client's row, and a second copy here would be a
                second answer to "does joining apply". */}
            <p className="os-caption">
              {account.joinOnDomain && account.domainStatus === "verified"
                ? `Joins on @${account.domain}.`
                : "Joining is off."}
            </p>
            <FormRow>
              <Button onClick={() => onOpenAccount(account.id)}>Open in Accounts</Button>
            </FormRow>
          </Panel>
        )}

        {members.snapshot.error ? (
          <Notice
            tone="error"
            sentence="This cluster did not return this group's members."
            detail={members.snapshot.error}
          />
        ) : null}

        {/* THE ABSENT ACT IS EXPLAINED WHERE THE ACTS ARE (rule 12). Archive is
            missing from this bar for an account-kind group whose client is still
            active, and the sentence that says why belongs beside the acts rather
            than floating under the Head -- a person looking for the control is
            looking here. */}
      </div>
      <ActionBar
        state={archived ? "Archived" : "Active"}
        detail={
          group.kind === "account" && accountStillActive
            ? "Archive the account to archive this group."
            : undefined
        }
        tone={archived ? "paused" : "live"}
        acts={acts}
      />
    </div>
  );
}

/** Account groups share the same permission editor as the account itself. */
export function GroupPage(props: Parameters<typeof LegacyGroupPage>[0]) {
  if (!props.group.accountId || props.group.status !== "active") return <LegacyGroupPage {...props} />;
  return <ManagedGroupPage key={props.group.id} {...props} />;
}
function ManagedGroupPage({ group, onBack, onOpenAccount, actions }: Parameters<typeof LegacyGroupPage>[0]) {
  const [canManage, setCanManage] = useState(false);
  const [editing, setEditing] = useState(false), [name, setName] = useState(group.name), [description, setDescription] = useState(group.description);
  return <div className="os-action-pane"><div className="os-action-body os-app-stack">
    <Head navigationKey={`group:${group.id}`} title={group.name} back={{ label: "Groups", onSelect: onBack }}>
      <Button onClick={() => onOpenAccount(group.accountId)}>Open account</Button>
      {canManage && group.kind === "custom" ? <Button onClick={() => setEditing(!editing)}>Edit group</Button> : null}
    </Head>
    {editing ? <Panel label="Group details"><Input id={`name-${group.id}`} label="Name" value={name} onChange={setName} /><Input id={`description-${group.id}`} label="Description" value={description} onChange={setDescription} />
      <Button disabled={!name.trim()} busy={!!actions.busyKey} onClick={() => void actions.groupUpdate(group.id, name, description).then(saved => { if (saved) setEditing(false); })}>Save</Button>
      <Button onClick={() => setEditing(false)}>Cancel</Button><RefusalLine actions={actions} />
    </Panel> : null}
    <AccountAccessEditor key={group.id} accountId={group.accountId} groupId={group.id} onAuthority={setCanManage} />
    {canManage && group.kind === "custom" ? <Button tone="danger" busy={!!actions.busyKey} onClick={() => void actions.groupArchive(group.id).then(saved => { if (saved) onBack(); })}>Archive group</Button> : null}
  </div></div>;
}
