import { useMemo, useState } from "react";
import { IdentityAdminClient } from "@znasllc-io/memql-sdk-core/identityadmin";
import { getRowByConceptAndId, type Row } from "@znasllc-io/memql-sdk-core/client";
import { useOsConnection } from "../../live/connection";
import { usePagedCollection } from "../../live/useLiveCollection";
import { LiveList } from "../../live/LiveList";
import { ActionBar } from "../../kit/ActionBar";
import { Button, Caption, CopyValue, Field, Head, Input, Notice, RecordRow, Select, accountRoleChoices, roleRungOf } from "../../kit";
import { roleDisplayName } from "../../kit/RankMark";
import { AccountPicker } from "../accounts/AccountPicker";
import { useAccountOptionsFeed } from "../accounts/tie";
import { useAccountAccess, type AccountAccess } from "../accounts/useAccountAccess";

import type { RoleCatalog } from "./useRoles";
import { mayAssign, rungRefusal, rungSentence, type AssignContext } from "./assign";
import { isPrimaryAccount } from "./invite";

import { LoadMore } from "../../kit/LoadMore";
import { Refine } from "../../kit";
import { useDebouncedValue } from "../../logs/useDebouncedValue";

const CONCEPT = "v1:identity:accessRequest";
// The account ladder, as AccountAccessEditor reads it.
const ACCOUNT_RANK: Record<string, number> = { owner: 400, developer: 300, admin: 200, member: 100, viewer: 50 };

/**
 * The roles the reviewer may give in this account: the ones Task C3's
 * IssueUserInvitation will accept from them, read from the roster it consumes
 * (`actorRole`, `canReplaceOwner`) so this screen offers what the engine will
 * take and the engine remains the check. Admin and above in the account give
 * the roles strictly below their own; Owner is given only by the primary owner
 * and only into a client account.
 */
export function rolesTheReviewerMayGive(access: AccountAccess | null): string[] {
  if (!access) return [];
  const own = ACCOUNT_RANK[access.actorRole] ?? 0;
  const below = own >= ACCOUNT_RANK.admin! ? accountRoleChoices.map(c => c.value).filter(role => (ACCOUNT_RANK[role] ?? 0) < own) : [];
  return access.canReplaceOwner && !access.primary ? ["owner", ...below] : below;
}

const text = (row: Row, key: string) => typeof row[key] === "string" ? row[key] as string : "";

export function AccessRequestsSection({ catalog, viewerRole, canReview }: { catalog: RoleCatalog; viewerRole: string; canReview: boolean }) {
  const connection = useOsConnection();
  const client = useMemo(() => connection?.dispatcher ? new IdentityAdminClient(connection.dispatcher) : null, [connection]);
  const [search, setSearch] = useState("");
  const needle = useDebouncedValue(search.trim(), 250);
  const requests = usePagedCollection<Row>(`users:access-requests:${needle}`, connection => ({
    concept: CONCEPT, actions: ["created", "updated"],
    seed: async (cursor, signal) => {
      const result = await connection.query.pendingAccessRequests({ search: needle || undefined }, { signal, cursor });
      return { rows: result.rows(), nextCursor: result.meta()?.cursor ?? "" };
    },
    reread: (id, signal) => getRowByConceptAndId(connection.query, CONCEPT, id, { signal }),
    inScope: row => text(row, "status") === "pending" && (!needle || ["name", "email", "additionalContext"].some(key => text(row, key).toLocaleLowerCase().includes(needle.toLocaleLowerCase()))),
  }));
  const [selected, select] = useState<Row | null>(null);
  const [role, setRole] = useState("");
  const [accountId, setAccountId] = useState("");
  const [accountRole, setAccountRole] = useState("");
  const accounts = useAccountOptionsFeed(Boolean(selected)).accounts;
  // THE ROLES FOLLOW THE ACCOUNT, as the identity node takes them (review R4,
  // finding 5; C3's table as E1 built it, component/identity/adminops
  // account_role_invitation.go). The primary account takes a role of the
  // cluster's own ladder and derives the role in the account from it, refusing
  // an empty one, a role scoped to a client, and an account role that is not
  // the one the cluster role means; so there one cluster role is asked for and
  // no account role is sent, as the invite page sends none. A client account
  // takes an account role the reviewer may give there and, as its cluster role,
  // Viewer (what an empty one becomes) or one of its own roles. Nothing the
  // node would refuse is offered, which is why the "internal team defaults"
  // choice went: refused on the primary account, and Viewer on a client's.
  const primary = isPrimaryAccount(accountId);
  const caller = roleRungOf(viewerRole);
  const assignContext: AssignContext = { kind: "invitation", callerRole: viewerRole, callerRank: caller?.rank ?? 0,
    callerIsOwner: caller?.slug === "owner", grants: catalog.grants, targetRole: "", targetRank: 0,
    targetIsOwner: false, targetAccountIds: accountId && !primary ? [accountId] : [] };
  const clusterRungs = !accountId ? [] : catalog.roles.filter(rung => primary ? rung.accountId === "" : rung.accountId === accountId && rung.active);
  // The primary account's roles follow the cluster's ladder, so its roster is not read.
  const accountAccess = useAccountAccess(primary ? "" : accountId).value;
  const givable = useMemo(() => rolesTheReviewerMayGive(accountAccess), [accountAccess]);
  // A choice the chosen account no longer offers is not a choice.
  const chosenRole = givable.includes(accountRole) ? accountRole : "";
  const chosenClusterRole = clusterRungs.some(rung => rung.slug === role && mayAssign(rung, assignContext)) ? role : "";
  const answered = accountId !== "" && (primary ? chosenClusterRole !== "" : chosenRole !== "");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<Awaited<ReturnType<IdentityAdminClient["reviewAccessRequest"]>> | null>(null);
  const review = async (decision: "approve" | "reject") => {
    if (!selected || !client || !canReview || busy || (decision === "approve" && !answered)) return;
    setBusy(true); setError("");
    try {
      // A rejection names no account; an approval names the one chosen and its
      // role there, which on the primary account the node derives.
      setResult(decision === "approve"
        ? await client.reviewAccessRequest(text(selected, "id"), decision, chosenClusterRole, note, {}, { accountId, accountRole: primary ? "" : chosenRole })
        : await client.reviewAccessRequest(text(selected, "id"), decision, chosenClusterRole, note));
      requests.reseed();
    } catch (err) { setError(err instanceof Error ? err.message : String(err)); }
    finally { setBusy(false); }
  };
  if (selected) return <div className="os-action-pane">
    <div className="os-action-body os-app-stack">
      <Head navigationKey={`request:${text(selected, "id")}`} title={text(selected, "name") || text(selected, "email")} back={{ label: "Access requests", onSelect: () => select(null) }} />
      <Caption>{text(selected, "email")}</Caption>
      {text(selected, "additionalContext") ? <p>{text(selected, "additionalContext")}</p> : null}
      {result ? <>
        <Notice tone="info" sentence={result.message} />
        {result.url ? <CopyValue value={result.url} label="Invitation link" /> : null}
        {result.emailError ? <Notice tone="warn" sentence="The invitation was created, but email delivery failed." detail={result.emailError} /> : null}
      </> : !canReview ? <Notice tone="info" sentence="An owner or admin can approve or reject this request." /> : <>
        <Field label="Account to join"><AccountPicker id="access-request-account" label="Account to join" required requiredLabel="Choose an account" accounts={accounts}
          value={accountId} onChange={next => { setAccountId(next); setAccountRole(""); setRole(""); }} /></Field>
        {primary ? <Field label="Role"><Select id="access-request-role" label="Role" value={chosenClusterRole} onChange={setRole}>
          <option value="" disabled>Choose a role</option>
          {clusterRungs.map(rung => <option key={rung.slug} value={rung.slug} disabled={!mayAssign(rung, assignContext)} title={rungSentence(rungRefusal(rung, assignContext))}>{rung.name}</option>)}
        </Select></Field> : null}
        {accountId && !primary && accountAccess && givable.length === 0 ? <Notice tone="info" sentence="You cannot invite anyone into this account." /> : null}
        {accountId && !primary && givable.length > 0 ? <Field label="Role in the account"><Select id="access-request-account-role" label="Role in the account" value={chosenRole} onChange={setAccountRole}>
          <option value="" disabled>Choose a role</option>
          {givable.map(value => <option key={value} value={value}>{roleDisplayName(value)}</option>)}
        </Select></Field> : null}
        {accountId && !primary && givable.length > 0 && clusterRungs.length > 0 ? <Field label="Cluster role"><Select id="access-request-role" label="Cluster role" value={chosenClusterRole} onChange={setRole}>
          <option value="">{roleDisplayName("viewer")}</option>
          {clusterRungs.map(rung => <option key={rung.slug} value={rung.slug} disabled={!mayAssign(rung, assignContext)} title={rungSentence(rungRefusal(rung, assignContext))}>{rung.name}</option>)}
        </Select></Field> : null}
        <Field label="Review note"><Input id="access-request-note" label="Review note" value={note} onChange={setNote} placeholder="Required when rejecting" /></Field>
      </>}
      {!client ? <Notice tone="warn" sentence="Reconnect to review this request." /> : null}
      {error ? <Notice tone="error" sentence={error} /> : null}
    </div>
    <ActionBar state={busy ? "Saving review" : result ? "Reviewed" : "Awaiting review"} tone={busy ? "busy" : "none"}
      acts={busy ? [] : [{ label: "Back", text: true, onAct: () => select(null) }, ...(result || !client || !canReview ? [] : [
        ...(note.trim() ? [{ label: "Reject", text: true, onAct: () => { void review("reject"); } }] : []),
        ...(answered ? [{ label: "Approve and invite", tone: "primary" as const, onAct: () => { void review("approve"); } }] : []),
      ])]} />
  </div>;
  return <div className="os-settings">
    <Head title="Access requests" />
    <Refine search={search} onSearch={setSearch} label="Search access requests" placeholder="Search access requests" />
    <Caption>Review who may join. Approval creates an invitation; an account is created when they accept it.</Caption>
    {requests.snapshot.error ? <Notice tone="error" sentence="Access requests could not be read."><Button onClick={requests.reseed}>Try again</Button></Notice> : null}
    <LiveList<Row> source={requests.source} rowId={row => text(row, "id")} fingerprint={row => `${text(row, "status")}|${text(row, "email")}`}
      label="Pending access requests" emptyText={needle ? "No access requests match." : "No access requests waiting for review."}
      renderRow={(row, tick) => <RecordRow name={text(row, "name") || text(row, "email")} secondary={text(row, "name") ? text(row, "email") : undefined}
        state="Pending" stateExtra={tick === "added" ? <span className="os-livelist-tick">new</span> : null}
        onOpen={() => { select(row); setRole(""); setAccountId(""); setAccountRole(""); setNote(""); setError(""); setResult(null); }} />} />
    <LoadMore feed={requests} />
  </div>;
}
