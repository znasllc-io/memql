import { useCallback, useEffect, useRef, useState } from "react";
import { renderMemQLValue, type Row } from "@znasllc-io/memql-sdk-core/client";
import { useOsConnection } from "../../live/connection";
import { notifyGrantWritten } from "../../system/roles";
import { flatten } from "../../kit/rows";

/** How a primary person came to be in a client account (the roster's `placedBy`):
 * its owner, the three places the engine writes for a recorded reason, or a
 * membership the account approved. */
export type PlacedBy = "owner" | "added" | "transfer" | "creator" | "boundary";
export interface AccountPerson {
  id: string; name: string; email: string; role: string; apps: string[];
  /** Their cluster role is unscoped at admin rank or above: primary staff. */
  primaryStaff?: boolean;
  /** On a client account, how a primary person came to be in it. */
  placedBy?: PlacedBy;
  /** For `added`, the name of the person whose approval placed them. */
  placedByName?: string;
}
export interface AccountAccess {
  /** `accountRole` is the role the invitation gives in the account; "owner" marks an owner invitation. Absent from a node of the previous release. */
  invitations?: { id: string; email: string; expiresAt: string; groupIds: string[]; accountRole?: string }[]; accountId: string; ownerUserId: string; primary: boolean;
  /** The role this account gave the reader, "" for somebody it has not added. */
  actorRole: string; clusterOwner: boolean; assignsApps: boolean; revision: string; apps: string[]; people: AccountPerson[]; candidates: AccountPerson[]; groups: { id: string; name: string; kind: string; apps: string[]; userIds: string[] }[];
  // Where the reader stands and what the engine accepts from them, computed by
  // the engine for this reader (component/memql/account_access.go, roster), so
  // the screen offers exactly those controls. REQUIRED, and never stood in for
  // by the role: the roster always sends all four, and an answer without them
  // is refused as incomplete (accountAccessFromRows) rather than read the way
  // an older release read the role (CLAUDE.md: no compatibility shims before
  // release).
  /** The account has the reader in it. */
  inAccount: boolean;
  /** The reader manages its people: Admin and above in it. */
  canManageMembers: boolean;
  /** The reader is shown its people, groups and invitations. */
  seesPeople: boolean;
  /** The reader may hand the account to a new owner. */
  canTransfer: boolean;
  /** The reader is the primary owner, who alone may invite a new owner into a client account (Task C3's rule). */
  canReplaceOwner?: boolean;
  /** An owner invitation for this account is waiting to be accepted: no second one may be sent. */
  ownerInvitationPending?: boolean;
}

/** One email an owner change would send, in the words the person will read.
 * `subject` and `text` are empty when the node has no renderer (`rendered` false). */
export interface OwnerChangeNotice { name: string; email: string; kind: string; subject: string; text: string }
/** What `accountOwnerChangePreview` answers: whether the engine would accept the
 * change, its refusal sentence when not, and the notices it would write. */
export interface OwnerChangePreview { allowed: boolean; refusal: string; rendered: boolean; notices: OwnerChangeNotice[] }

export function ownerChangePreviewFromRows(rows: Row[]): OwnerChangePreview {
  if (!rows.length) throw new Error("What the change would send could not be read.");
  const row = flatten(rows[0]!) as Record<string, unknown>;
  if (typeof row.allowed !== "boolean" || !Array.isArray(row.notices)) throw new Error("The preview returned an incomplete answer.");
  const text = (value: unknown) => (typeof value === "string" ? value : "");
  return {
    allowed: row.allowed, refusal: text(row.refusal), rendered: row.rendered === true,
    notices: row.notices.map(item => {
      const notice = (item ?? {}) as Record<string, unknown>, to = (notice.to ?? {}) as Record<string, unknown>;
      return { name: text(to.name), email: text(to.email), kind: text(notice.kind), subject: text(notice.subject), text: text(notice.text) };
    }),
  };
}

export function accountAccessCall(name: "accountAccess" | "accountAccessUpdate" | "accountOwnerChangePreview", args: Record<string, unknown>): string {
  return `builtin ${name}(${Object.entries(args).filter(([, value]) => value !== undefined).map(([key, value]) => `${key}: ${renderMemQLValue(value)}`).join(", ")})`;
}
export function accountAccessFromRows(rows: Row[]): AccountAccess {
  if (!rows.length) throw new Error("Account access could not be read.");
  const row = flatten(rows[0]!);
  if (typeof row.accountId !== "string" || !Array.isArray(row.people) || typeof row.revision !== "string"
    || ["inAccount", "canManageMembers", "seesPeople", "canTransfer"].some(flag => typeof row[flag] !== "boolean")) throw new Error("Account access returned an incomplete answer.");
  return row as unknown as AccountAccess;
}

/** Re-read on mount/reconnect and after edits. The revision prevents a retained
 * screen from overwriting another manager's changes. Failed writes keep drafts. */
export function useAccountAccess(accountId: string) {
  const connection = useOsConnection();
  const [value, setValue] = useState<AccountAccess | null>(null), [error, setError] = useState(""), [busy, setBusy] = useState(false), [loading, setLoading] = useState(true), [nonce, setNonce] = useState(0);
  const generation = useRef(0), writing = useRef(false);
  const [readAt, setReadAt] = useState("");
  const reload = useCallback(() => setNonce(current => current + 1), []);
  useEffect(() => {
    const current = ++generation.current, controller = new AbortController();
    setValue(null); setError(""); setLoading(true);
    if (connection && accountId) void connection.query.executeNamed("accountAccess", accountAccessCall("accountAccess", { accountId }), { signal: controller.signal })
      .then(result => { if (current === generation.current && !controller.signal.aborted) { setValue(accountAccessFromRows(result.rows())); setReadAt(new Date().toISOString()); } })
      .catch((cause: unknown) => { if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : String(cause)); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => { generation.current++; controller.abort(); };
  }, [connection, accountId, nonce]);
  /** A quiet re-read: the roster is replaced when it lands and nothing else moves,
   * so a screen holding something shown once (an invitation's link) keeps it.
   * A failed read changes nothing; the next Refresh says why. */
  const refresh = useCallback(async () => {
    if (!connection || !accountId) return;
    const current = generation.current;
    try {
      const result = await connection.query.executeNamed("accountAccess", accountAccessCall("accountAccess", { accountId }));
      if (current === generation.current) { setValue(accountAccessFromRows(result.rows())); setReadAt(new Date().toISOString()); }
    } catch { /* kept quiet on purpose, see above */ }
  }, [connection, accountId]);
  /** What changing the owner to this person would do and send (written by nothing). */
  const previewOwnerChange = useCallback(async (userId: string): Promise<OwnerChangePreview> => {
    if (!connection) throw new Error("Not connected to the cluster.");
    const result = await connection.query.executeNamed("accountOwnerChangePreview", accountAccessCall("accountOwnerChangePreview", { accountId, userId }));
    return ownerChangePreviewFromRows(result.rows());
  }, [connection, accountId]);
  const change = async (args: Record<string, unknown>): Promise<boolean> => {
    if (!connection || !value || writing.current) return false;
    const current = generation.current;
    writing.current = true; setBusy(true); setError("");
    try {
      const result = await connection.query.executeNamed("accountAccessUpdate", accountAccessCall("accountAccessUpdate", { ...args, accountId, revision: value.revision }));
      if (current !== generation.current) return false;
      setValue(accountAccessFromRows(result.rows())); setReadAt(new Date().toISOString()); notifyGrantWritten(); return true;
    } catch (cause) {
      if (current === generation.current) setError(cause instanceof Error ? cause.message : String(cause));
      return false;
    } finally { writing.current = false; setBusy(false); }
  };
  return { value, error, loading, busy, reload, refresh, previewOwnerChange, change, readAt };
}
