import { Shield } from "lucide-react";
import { Wizard } from "../../kit/Wizard";
import { Fact, Facts } from "../../kit";
import { accountNameFrom } from "../accounts/rows";
import { useEffect, useMemo, useState } from "react";

import {
  Field,
  Input,
  Select,
  roleRungOf,
  type Stop,
} from "../../kit";
import { type Act } from "../../kit/ActionBar";
import { AccountPicker } from "../accounts/AccountPicker";
import type { AccountRow } from "../accounts/rows";
import type { UsersActions } from "./actions";
import { Grid } from "./GridView";
import { heldPairs } from "./grid";
import { RefusalLine } from "./PersonPage";
import type { RoleRow } from "./rows";
import { ladderDescending, type RoleCatalog } from "./useRoles";

// A NEW ROLE: Name, Start from, Permissions, Scope, Review.
// The stops depend on each other -- what you start from prefills the
// grid and proposes the rank, and the rank decides whether the role is staff.

/** The slug a display name derives to: kebab-case, letters and digits only. */
export function slugFrom(name: string): string {
  return name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

/**
 * The rank to propose for a role starting from `base`.
 *
 * THE BASE'S RANK PLUS 20, or the next free slot above it. The catalog's base
 * ranks are spaced 100 apart precisely so a custom role slots between two of
 * them, and proposing a taken rank would be proposing a value the engine
 * refuses (`rank-not-taken` is one of roleCreate's guards).
 */
export function proposeRank(base: RoleRow | null, ladder: readonly RoleRow[], callerRank: number): number {
  const taken = new Set(ladder.map((r) => r.rank));
  let proposed = (base?.rank ?? 0) + 20;
  while (taken.has(proposed) && proposed < callerRank) proposed += 1;
  return proposed;
}

/** Where a proposed rank lands on the ladder, in words. */
export function placementSentence(rank: number, ladder: readonly RoleRow[]): string {
  const below = [...ladder].filter((r) => r.rank < rank).sort((a, b) => b.rank - a.rank)[0];
  const above = [...ladder].filter((r) => r.rank > rank).sort((a, b) => a.rank - b.rank)[0];
  if (below && above) return `Placed just above ${below.name}, below ${above.name}.`;
  if (below) return `Placed just above ${below.name}.`;
  if (above) return `Placed below ${above.name}.`;
  return "";
}

export function NewRolePage({
  initialAccountId = "",
  catalog,
  accounts,
  actions,
  viewerRole,
  onBack,
  onCreated,
}: {
  initialAccountId?: string;
  catalog: RoleCatalog;
  accounts: readonly AccountRow[];
  actions: UsersActions;
  viewerRole: string;
  onBack: () => void;
  onCreated: (slug: string) => void;
}) {
  const ladder = useMemo(() => ladderDescending(catalog.roles), [catalog.roles]);
  const callerRank = roleRungOf(viewerRole)?.rank ?? 0;
  const callerHolds = useMemo(() => heldPairs(catalog.grants, viewerRole), [catalog.grants, viewerRole]);

  const [open, setOpen] = useState(0);
  const [furthest, setFurthest] = useState(0);
  function go(index: number) { setOpen(index); setFurthest(held => Math.max(held, index)); }
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [baseSlug, setBaseSlug] = useState("");
  const [rank, setRank] = useState(0);
  const [grants, setGrants] = useState<string[]>([]);
  const [accountId, setAccountId] = useState(initialAccountId);

  // A RANK IS PROPOSED BEFORE ANYBODY CHOOSES A BASE. The rail opens with the
  // ladder already read, and a rank of 0 would draw the new rung below every
  // existing one and withhold the forward action until somebody typed a
  // number -- a form that is answered and still will not go.
  useEffect(() => {
    if (rank !== 0 || ladder.length === 0) return;
    setRank(proposeRank(null, ladder, callerRank));
  }, [rank, ladder, callerRank]);

  const base = ladder.find((r) => r.slug === baseSlug) ?? null;
  const derived = slug === "" ? slugFrom(name) : slug;
  // Primary staff begin at the admin rung (the engine's auth.IsClusterOperator:
  // unscoped, admin rank and above), so that is where the sentence below starts.
  const adminRank = catalog.roles.find((r) => r.slug === "admin")?.rank ?? Number.MAX_SAFE_INTEGER;

  const rankTaken = ladder.some((r) => r.rank === rank);
  const rankTooHigh = rank >= callerRank;

  function chooseBase(next: string) {
    setBaseSlug(next);
    const chosen = ladder.find((r) => r.slug === next) ?? null;
    setGrants(chosen === null ? [] : heldPairs(catalog.grants, chosen.slug));
    setRank(proposeRank(chosen, ladder, callerRank));
  }

  const stops: Stop[] = [
    {
      id: "name",
      name: "Name",
      state: name.trim() === "" ? "open" : "done",
      sentence: "What people will call this role.",
      answer: name.trim() === "" ? "" : `${name.trim()} (${derived})`,
      body: (
        <>
          {/* NO `Field` label here: the STOP is called Name, and rule 7 is
              that a scope is named in one place. The two below carry labels
              because the stop they sit in is called something else. */}
          <Input
            id="role-name"
            label="Name"
            value={name}
            onChange={setName}
            placeholder="Field engineer"
          />
          {/* THE SLUG APPEARS ONCE THERE IS ONE. Before a name is typed the
              sentence would read "the slug is ..." and the box below it would
              be an empty field for a value nothing derives -- two controls
              asking for the same thing, one of which cannot be answered. */}
          {derived === "" ? (
            <p className="os-caption">
              The slug derives from the name. It is what the cluster stores, and it never changes
              once the role exists.
            </p>
          ) : (
            <>
              <p className="os-caption">
                The slug is <span className="os-role-slug">{derived}</span>, and it is what the
                cluster stores. It never changes once the role exists.
              </p>
              <Field label="Slug">
                <Input id="role-slug" label="Slug" value={derived} onChange={setSlug} />
              </Field>
            </>
          )}
        </>
      ),
    },
    {
      id: "base",
      name: "Start from",
      state: baseSlug === "" ? "waiting" : "done",
      sentence: "A role to start from.",
      answer: base === null ? "" : base.name,
      body: (
        <>
          <Select id="role-base" label="Start from" value={baseSlug} onChange={chooseBase}>
            <option value="">Nothing -- start empty</option>
            {ladder.map((rung) => (
              <option key={rung.slug} value={rung.slug}>
                {rung.name}
              </option>
            ))}
          </Select>
          <Field label="Authority">
            <Select id="role-authority" label="Authority" value={String(rank)} onChange={value => setRank(Number(value))}>
              {[null, ...ladder].map(rung => ({ rung, rank: proposeRank(rung, ladder, callerRank) })).filter(choice => choice.rank < callerRank).map(choice =>
                <option key={choice.rank} value={String(choice.rank)}>{choice.rung ? `Above ${choice.rung.name}` : "Below existing roles"}</option>)}
            </Select>
          </Field>
          <p className="os-caption">{placementSentence(rank, ladder)}</p>
          {accountId === "" && rank >= adminRank ? (
            // NOT "every account" any more (client approval, step 1): a person
            // at this level holds a role in the primary account by rule, and
            // reaches a client account only once that account adds them.
            <p className="os-caption">
              A cluster role at this level works in the primary account, and in a client account only once that account adds the person.
            </p>
          ) : null}
          {rankTaken ? (
            <p className="os-caption">
              That position is already taken. Choose another authority level.
            </p>
          ) : null}
          {rankTooHigh ? (
            <p className="os-caption">
              Choose an authority level below your own role.
            </p>
          ) : null}
        </>
      ),
    },
    {
      id: "permissions",
      name: "Permissions",
      state: grants.length > 0 ? "done" : "waiting",
      sentence: "What somebody holding it can do.",
      answer: grants.length === 0 ? "" : `${grants.length} permissions`,
      body: (
        <Grid
          held={grants}
          callerHolds={callerHolds}
          editable
          label="What this role will hold"
          onToggle={(pair, next) =>
            setGrants((held) => (next ? [...held, pair] : held.filter((p) => p !== pair)))
          }
        />
      ),
    },
    {
      id: "scope",
      name: "Scope",
      state: "waiting",
      sentence: "Cluster-wide, or one organization.",
      answer: accountId === "" ? "Everywhere" : accountId,
      body: (
        <>
          <AccountPicker
            value={accountId}
            onChange={setAccountId}
            accounts={[...accounts]}
            id="role-scope"
            label="The organization this role is confined to"
            emptyLabel="Cluster-wide"
          />
          <p className="os-caption">
            An organization role can be assigned only to members of that organization. Its rank does not grant cluster administration or access to other organizations. Choose its allowed apps in Settings → Access after creating it.
          </p>
        </>
      ),
    },
  ];

  const answered = name.trim() !== "" && derived !== "" && rank > 0 && !rankTaken && !rankTooHigh;
  const acts: Act[] = answered
    ? [
        {
          label: "Create role",
          tone: "primary",
          busy: actions.busyKey === `role:new:${derived}`,
          onAct: () =>
            void actions
              .roleCreate({
                slug: derived,
                name: name.trim(),
                rank,
                description: "",
                grants,
                accountId,
              })
              .then((created) => {
                // NULL is the refusal; anything else is written. See
                // NewGroupForm for why the two are told apart.
                if (created !== null) onCreated(created === "" ? derived : created);
              }),
        },
      ]
    : [];

  stops.push({ id: "review", name: "Review", sentence: "Check, then create.", state: "ahead", body: <Facts><Fact label="Role" value={name.trim()} /><Fact label="Authority" value={placementSentence(rank, ladder)} /><Fact label="Scope" value={accountNameFrom(accounts, accountId) || "Cluster-wide"} /><Fact label="Permissions" value={grants.length} /></Facts> });
  const busy = actions.busyKey === `role:new:${derived}`;
  const ready = open === 0 ? name.trim() !== "" && derived !== "" : open === 1 ? rank > 0 && !rankTaken && !rankTooHigh : answered;
  const footer: Act[] = busy ? [] : [{ label: "Cancel", text: true, onAct: onBack }];
  if (open === 4) footer.push(...acts);
  else if (ready && !busy) footer.push({ label: "Next", tone: "primary", onAct: () => go(open + 1) });
  return <Wizard icon={<Shield size={20} aria-hidden />} title="New role" label="What this role is" back={{ label: "Roles", onSelect: onBack }} steps={stops.map((stop, index) => ({ ...stop, state: index === open ? "open" : index < open ? "done" : index <= furthest ? "waiting" : "ahead" }))} open={stops[open]!.id} onOpen={id => { const index = stops.findIndex(stop => stop.id === id); if (!busy && index >= 0 && index <= furthest) setOpen(index); }} status={{ word: busy ? "Creating role" : open === 4 ? "Ready to create" : stops[open]!.name, detail: open === 1 && !ready ? "Choose an authority level below your own role." : undefined, tone: busy ? "busy" : "none" }} acts={footer} notices={<RefusalLine actions={actions} />} />;

}
