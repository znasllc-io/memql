import { useEffect, useState } from "react";

import { useOsConnection } from "../../live/connection";
import { useSessionIfPresent } from "../../chrome/access";
import { holds } from "../../system/roles";

// How many sessions a person currently has, for the detail panel.
//
// ===========================================================================
// WHY THIS READS sessionsForSubjectAdmin AND NOT THE SELF-SCOPED SIBLING
// ===========================================================================
// They are two queries over the same rows, and the difference is what makes
// one of them safe to run from a browser.
//
// `authSessionsForSelfIncludingRevoked` answers about the CALLER and takes no
// argument at all (memql#4768) -- which is exactly right for the revoke
// handlers it backs, and useless here: this panel is an operator looking at
// somebody else.
//
// This panel passes an id the reader clicked, from a browser. So it uses
// `sessionsForSubjectAdmin` (memql#4734), which carries
// `@requiresCapability("update", "principal")` -- owner, developer and admin
// hold it (epic memql#5166; developer from 2026-11-25)
// as a top-level conjunct and projects `authSessionAdminSummary` -- no token
// digests at all. Rendering a COUNT never needed the keys the auth hot path
// looks rows up by.
//
// THE BARE ID IS ENOUGH. This passes the bare id the app holds, as every
// client must (a client never composes a canonical id). A session row names
// its person in one of two spellings -- the session somebody signed up with
// holds the bare id, every later one the canonical id -- and the query asks
// for both (dsl/identity/queries.memql). Until 2026-12-07 it compared one, so
// this panel listed a person's first session and none after it.
//
// BEST-EFFORT BY CONTRACT. A refusal or a failure degrades to "--" and never
// fails the panel: the sessions count is the least important line on it, and
// a person's role and sign-in policy must still render on a cluster where
// this read does not answer.

/**
 * The word the count is qualified with, and it is not decoration.
 *
 * The read pages at 50. An account with more than fifty sessions in its
 * history would report fifty as a TOTAL, which is false; reporting it as
 * "recent" is true at every size. There is no time window here -- "recent"
 * names the page, not a duration.
 */
const COUNT_QUALIFIER = "recent";

export interface SessionsCount {
  /** What the Fact renders: a number, "--" when unknown, or "0". */
  label: string;
  /** Null while in flight or unavailable. */
  count: number | null;
}

interface SessionRow {
  revokedAt?: unknown;
  expiresAt?: unknown;
}

/**
 * Live sessions among the newest 50 rows.
 *
 * COUNTED CLIENT-SIDE, and the query deliberately returns revoked rows so it
 * can be: a reader has to be able to tell "signed in on three devices" from
 * "signed in once and revoked twice", and a query that pre-filtered would make
 * those two look identical.
 *
 * The label's qualifier is explained on COUNT_QUALIFIER.
 */
function countLive(rows: readonly SessionRow[], now: number): number {
  let live = 0;
  for (const row of rows) {
    const revoked = typeof row.revokedAt === "string" ? row.revokedAt.trim() : "";
    if (revoked !== "") continue;
    const expires = typeof row.expiresAt === "string" ? Date.parse(row.expiresAt) : NaN;
    // An UNPARSEABLE or absent expiry counts as live. The alternative is
    // dropping a session we could not date, which understates the answer --
    // and this number exists to tell somebody how many ways into an account
    // are currently open.
    if (Number.isFinite(expires) && expires <= now) continue;
    live += 1;
  }
  return live;
}

export function useSessionsCount(userId: string): SessionsCount {
  const connection = useOsConnection();
  useSessionIfPresent(); // Re-render when the session's effective grants change.
  const permitted = holds("update", "principal");
  const [count, setCount] = useState<number | null>(null);

  useEffect(() => {
    setCount(null);
    if (connection === null || userId === "" || !permitted) return;
    const controller = new AbortController();
    let live = true;
    void (async () => {
      try {
        const result = await connection.query.sessionsForSubjectAdmin(
          { subject: userId },
          { signal: controller.signal },
        );
        if (!live) return;
        setCount(countLive(result.rows() as SessionRow[], Date.now()));
      } catch {
        // Refused, or unavailable. Either way the panel says "--" and carries
        // on; see the header note.
        if (live) setCount(null);
      }
    })();
    return () => {
      live = false;
      controller.abort();
    };
  }, [connection, userId, permitted]);

  return {
    count: permitted ? count : null,
    label: !permitted || count === null ? "--" : `${count} ${COUNT_QUALIFIER}`,
  };
}

export { countLive as countLiveSessions };

// ---------------------------------------------------------------------------
// The sessions themselves, for the person page's Sign-in panel
// ---------------------------------------------------------------------------

/** One session, projected from `authSessionAdminSummary`. */
export interface SessionRowView {
  id: string;
  source: string;
  clientLabel: string;
  firstAuthenticatedAt: string;
  lastActivityAt: string;
  expiresAt: string;
  revokedAt: string;
  revokedReason: string;
}

export interface SessionsView {
  /** The live ones, newest activity first. */
  live: SessionRowView[];
  /** True while the read is in flight or has never answered. */
  unknown: boolean;
  reload: () => void;
}

/**
 * A person's live sessions, listed.
 *
 * THE SAME READ THE COUNT USES, and the same best-effort contract: a refusal
 * leaves `unknown` true and the panel says so, rather than rendering an empty
 * list. "Nobody is signed in" and "we could not ask" are different answers, and
 * only one of them is a reason to stop worrying.
 *
 * It re-reads on demand rather than subscribing: `v1:identity:authSession`
 * carries no browser broadcast rule, so a subscription would be a promise this
 * cluster does not keep. Ending one re-reads.
 */
export function useSessions(userId: string): SessionsView {
  const connection = useOsConnection();
  useSessionIfPresent();
  const permitted = holds("update", "principal");
  const [live, setLive] = useState<SessionRowView[] | null>(null);
  const [nonce, setNonce] = useState(0);

  useEffect(() => {
    setLive(null);
    if (connection === null || userId === "" || !permitted) return;
    const controller = new AbortController();
    let alive = true;
    void (async () => {
      try {
        const result = await connection.query.sessionsForSubjectAdmin(
          { subject: userId },
          { signal: controller.signal },
        );
        if (!alive) return;
        const now = Date.now();
        const rows = (result.rows() as Record<string, unknown>[]).map(sessionView);
        setLive(
          rows
            .filter((row) => row.revokedAt === "" && !hasExpired(row.expiresAt, now))
            .sort((a, b) => b.lastActivityAt.localeCompare(a.lastActivityAt)),
        );
      } catch {
        if (alive) setLive(null);
      }
    })();
    return () => {
      alive = false;
      controller.abort();
    };
  }, [connection, userId, nonce, permitted]);

  return {
    live: permitted ? live ?? [] : [],
    unknown: !permitted || live === null,
    reload: () => setNonce((n) => n + 1),
  };
}

function sessionView(row: Record<string, unknown>): SessionRowView {
  const read = (key: string) => (typeof row[key] === "string" ? (row[key] as string) : "");
  return {
    id: read("id"),
    source: read("source"),
    clientLabel: read("clientLabel"),
    firstAuthenticatedAt: read("firstAuthenticatedAt"),
    lastActivityAt: read("lastActivityAt"),
    expiresAt: read("expiresAt"),
    revokedAt: read("revokedAt"),
    revokedReason: read("revokedReason"),
  };
}

/** An unparseable or absent expiry counts as live -- see countLive. */
function hasExpired(expiresAt: string, now: number): boolean {
  const at = Date.parse(expiresAt);
  return Number.isFinite(at) && at <= now;
}
