import { useMemo, useState, type ReactNode } from "react";

import { useSessionIfPresent } from "../../chrome/access";
import { useReading, type Reading } from "../../cluster/reading";
import {
  Button,
  Caption,
  Field,
  Head,
  InlineSkeleton,
  Input,
  Notice,
  RecordList,
  RecordListSkeleton,
  RecordRow,
  RoleSelect,
  accountRoleChoices,
  type ButtonTone,
  type RoleChoice,
} from "../../kit";
import { AutoRefresh } from "../../kit/AutoRefresh";
import { PageHelp } from "../../kit/pageHelp";
import { InPlaceAsk } from "../../kit/pressHold";
import { roleDisplayName } from "../../kit/RankMark";
import { useOsConnection } from "../../live/connection";
import { holds } from "../../system/roles";
import { AccountPicker } from "./AccountPicker";
import {
  PLACEMENT_RESOURCE,
  clientQuestion,
  deactivateQuestion,
  ownsAccount,
  personName,
  placeableAccounts,
  placementCalls,
  placementRefusal,
  primaryQuestion,
  startingRole,
  type PersonToPlace,
  type PlaceRole,
  type PlacementCalls,
  type PlacementRefusal,
} from "./placement";
import { SELF_ACCOUNT_ID } from "./rows";
import { useAccountOptionsFeed } from "./tie";

// ACCOUNTS > PEOPLE TO PLACE (client approval design 2026-11-28, step 4, D13):
// the people who are in no account, each placed by the cluster's owner in the
// primary account or a client account at a role, or deactivated. Nothing
// places them on its own, because a place opens an account's shared rows to
// the person. The engine decides and writes (component/memql/
// account_placement.go); this section lists the people and asks.
//
// THE OWNER'S, BY SEED. The section requires `read app:accounts/placement`,
// both builtins `execute` on it, seeded on the owner role alone; the handlers
// require the caller's own session and the engine the primary account's owner.
// Somebody who reaches the section without the part (an old link, a part
// withdrawn) is told who places people, and nothing is read for them. A second
// owner-role person holds the part and is refused by the engine, which the
// page shows as a refusal.
//
// A WORKLIST, SO EACH ROW CARRIES ITS OWN ACTS (DESIGN.md, "Record lists"): the
// row's actions slot holds the three, and the one pressed asks its question in
// place under the row (`InPlaceAsk`, rule 12: its buttons are held a moment
// after it appears and after it changes). The question restates the
// consequence; the act stands only once the question can be answered (rule 12:
// absent, never disabled). Dependent choices follow rule 5: Developer stays in the list for a
// client account the reader does not own, cannot be chosen, and says why, and
// while Developer is chosen such an account cannot be, so the two choices
// never disagree and neither changes the other.
//
// READ ON DEMAND, NOT LIVE. The list is computed from every person, group and
// membership (accountlessFrom); no single event carries it. It is read when the
// section opens, again after every act (placed or refused: a refusal can mean
// the rows moved), and quietly every minute while it is in view (DESIGN rule 1:
// no refresh button; `AutoRefresh` for a read that cannot subscribe). An act's
// read is a revision, which waits for a read already running rather than being
// lost behind it, so the list after an act was read after the act.
//
// NO UNSEEN-UPDATE DOTS (README). A person placed elsewhere leaves the list at
// the next read; nothing marks what changed.

/** Who places people, for a person the section is not for. */
const NOT_YOURS = "The cluster's owner places people who are in no account.";

export function PlacementSection() {
  const session = useSessionIfPresent();
  const epoch = session?.accessEpoch ?? 0;
  // Read at render and again when access changes (accessEpoch): the shell's
  // section list asks `read`, the builtins ask `execute`.
  const allowed = useMemo(() => holds("read", PLACEMENT_RESOURCE) && holds("execute", PLACEMENT_RESOURCE), [epoch]);
  if (!allowed) {
    return (
      <div className="os-app-stack">
        <Head title="People to place" />
        <Notice sentence={NOT_YOURS} />
      </div>
    );
  }
  return <PlacementPage me={session?.access?.userId ?? ""} />;
}

function PlacementPage({ me }: { me: string }) {
  const connection = useOsConnection();
  const calls = useMemo(() => placementCalls(connection), [connection]);
  const read = useMemo(() => (calls === null ? null : (signal: AbortSignal) => calls.people(signal)), [calls]);
  // Bumped after every act: a revision read waits for one already running.
  const [revision, setRevision] = useState(0);
  const reading = useReading<PersonToPlace[]>("accounts:placement", read, revision);
  const people = reading.value;
  const changed = () => setRevision((n) => n + 1);

  return (
    <div className="os-app-stack">
      <Head title="People to place" meta={people !== null && people.length > 0 ? `${people.length} waiting` : undefined} />
      <PageHelp title="People to place">
        <p>The people listed here are in no account: no account has added them, and they are not primary staff, who are in the primary account by their role. Nothing places them on its own.</p>
        <p>Placing somebody in the primary account opens its shared work to them and makes their cluster role the role you choose. Placing somebody in a client account gives them that role in it, and its owner is told by email unless they are a primary person. Only an account's owner makes somebody a Developer of it, so Developer is offered only for an account you own.</p>
        <p>Deactivate suspends their account with the reason you give, as Deactivate in Users does, and takes them off this list. You can reactivate them in Users.</p>
      </PageHelp>
      <AutoRefresh enabled={calls !== null} busy={reading.state === "reading"} onRefresh={reading.reread} intervalMs={60_000} />
      <Body people={people} reading={reading} calls={calls} me={me} onChanged={changed} />
    </div>
  );
}

function Body({ people, reading, calls, me, onChanged }: {
  people: PersonToPlace[] | null;
  reading: Reading<PersonToPlace[]>;
  calls: PlacementCalls | null;
  me: string;
  onChanged: () => void;
}) {
  if (people === null) {
    if (reading.state === "failed") {
      const refusal = placementRefusal(reading.error, "accountlessPeople", "The people to place could not be read.");
      return (
        <Notice tone="error" sentence={refusal.sentence} next={refusal.meaning || undefined} detail={refusal.detail}>
          <Button onClick={reading.reread}>Try again</Button>
        </Notice>
      );
    }
    if (reading.state === "unread") return <Notice sentence="People to place loads when the cluster connects." />;
    return <RecordListSkeleton label="Loading people to place" rows={3} />;
  }
  if (people.length === 0) return <Caption>Everybody has an account.</Caption>;
  return (
    <RecordList as="ul" label="People in no account">
      {people.map((person) => (
        <li key={person.id}>
          <PersonLine person={person} calls={calls} me={me} onChanged={onChanged} />
        </li>
      ))}
    </RecordList>
  );
}

type Asking = "primary" | "client" | "deactivate";

/** One person: the row, and the question one of their acts is asking. */
function PersonLine({ person, calls, me, onChanged }: {
  person: PersonToPlace;
  calls: PlacementCalls | null;
  me: string;
  onChanged: () => void;
}) {
  const name = personName(person);
  const [asking, setAsking] = useState<Asking | null>(null);
  // What an act did, in one word, while the list is read again: the row then
  // takes no second act, and leaves at the read.
  const [done, setDone] = useState("");

  async function run(act: () => Promise<void>, doneWord: string, refusedSentence: string, construct: string): Promise<PlacementRefusal | null> {
    if (calls === null) return placementRefusal(new Error("Not connected to the cluster, so nothing was written."), construct, refusedSentence);
    try {
      await act();
      setAsking(null);
      setDone(doneWord);
      return null;
    } catch (err: unknown) {
      return placementRefusal(err, construct, refusedSentence);
    } finally {
      onChanged();
    }
  }

  const place = (accountId: string, role: PlaceRole) =>
    run(() => calls!.place(person.id, accountId, role), "Placed", `${name} was not placed.`, "accountlessPlace");
  const deactivate = (reason: string) =>
    run(() => calls!.deactivate(person.id, reason), "Deactivated", `${name} was not deactivated.`, "setUserSuspended");
  const cancel = () => setAsking(null);

  // THE THREE ACTS STAY WHERE THEY STAND while one of them asks (as a backup's
  // Edit does, files/backups): the question opens under the row, the act that
  // opened it says so (`aria-expanded`), and another act asks its own question
  // instead. Pressing the open one again keeps it open rather than closing it,
  // so the second click of a double-click cannot take back the first. Cancel
  // closes it. Once an act has been done no act is left, and the row says what
  // was done until the list read after it takes the row away.
  const opener = (kind: Asking, label: string, text: string) => (
    <Button onClick={() => setAsking(kind)} ariaExpanded={asking === kind} ariaLabel={label}>{text}</Button>
  );
  return (
    <>
      <RecordRow
        name={name}
        secondary={person.email || undefined}
        state={done || undefined}
        tone={done === "Deactivated" ? "muted" : "accent"}
        actions={done !== "" ? undefined : (
          <>
            {opener("primary", `Place ${name} in the primary account`, "Place in the primary account")}
            {opener("client", `Place ${name} in a client account`, "Place in a client account")}
            {opener("deactivate", `Deactivate ${name}`, "Deactivate")}
          </>
        )}
      >
        <span title="Cluster role">{roleDisplayName(person.role)}</span>
      </RecordRow>
      {asking === "primary" ? <PrimaryAsk person={person} onPlace={place} onCancel={cancel} /> : null}
      {asking === "client" ? <ClientAsk person={person} me={me} onPlace={place} onCancel={cancel} /> : null}
      {asking === "deactivate" ? <DeactivateAsk person={person} onDeactivate={deactivate} onCancel={cancel} /> : null}
    </>
  );
}

/** What a question offers to confirm, or null while it cannot be answered yet. */
interface AskAct {
  label: string;
  tone: ButtonTone;
  busyLabel: string;
  run: () => Promise<boolean>;
}

/**
 * One question asked in place: its choices, the sentence that restates what
 * confirming does, a refusal in words with the cluster's text under it, then
 * Cancel and the act on the right edge (rule 8).
 *
 * THE HOLD WRAPS THE QUESTION AND ITS BUTTONS, NOT THE CHOICES (`InPlaceAsk`:
 * "the question too, where it can change while the same buttons stay"). Each
 * choice rewrites the question under the same Place, so Place takes no press
 * for a moment after any change, and none in the moment the question appears,
 * which is where the second click of the press that asked it lands. A choice
 * answers nothing, so the pickers stay free to press.
 */
function AskFrame({ label, question, refusal, act, onCancel, children }: {
  label: string;
  question: string;
  refusal: PlacementRefusal | null;
  act: AskAct | null;
  onCancel: () => void;
  children: ReactNode;
}) {
  return (
    <div role="group" aria-label={label} className="os-placement-ask">
      <div className="os-placement-fields">{children}</div>
      <InPlaceAsk className="os-placement-answer">
        {question === "" ? null : <Caption>{question}</Caption>}
        {refusal === null ? null : <Notice tone="error" sentence={refusal.sentence} next={refusal.meaning || undefined} detail={refusal.detail} />}
        <div className="os-panel-actions">
          <Button onClick={onCancel}>Cancel</Button>
          {act === null ? null : (
            <Button tone={act.tone} busyLabel={act.busyLabel} onClick={act.run}>
              {refusal === null ? act.label : "Try again"}
            </Button>
          )}
        </div>
      </InPlaceAsk>
    </div>
  );
}

/** Run an act and keep its refusal for the frame; resolves whether it happened. */
function useAskAct(): [PlacementRefusal | null, (act: () => Promise<PlacementRefusal | null>) => Promise<boolean>] {
  const [refusal, setRefusal] = useState<PlacementRefusal | null>(null);
  const run = async (act: () => Promise<PlacementRefusal | null>) => {
    const refused = await act();
    setRefusal(refused);
    return refused === null;
  };
  return [refusal, run];
}

function PrimaryAsk({ person, onPlace, onCancel }: {
  person: PersonToPlace;
  onPlace: (accountId: string, role: PlaceRole) => Promise<PlacementRefusal | null>;
  onCancel: () => void;
}) {
  const name = personName(person);
  const [role, setRole] = useState<PlaceRole>(() => startingRole(person.role));
  const [refusal, run] = useAskAct();
  return (
    <AskFrame
      label={`Place ${name} in the primary account`}
      question={primaryQuestion(person, role)}
      refusal={refusal}
      act={{ label: "Place", tone: "primary", busyLabel: "Placing…", run: () => run(() => onPlace(SELF_ACCOUNT_ID, role)) }}
      onCancel={onCancel}
    >
      <Field label="Role">
        <RoleSelect label="Role" value={role} onChange={(next) => setRole(next as PlaceRole)} />
      </Field>
    </AskFrame>
  );
}

/** Developer's own line, said in the option whether or not it can be chosen (rule 5). */
const DEVELOPER_HINT = "Only in accounts you own";

function ClientAsk({ person, me, onPlace, onCancel }: {
  person: PersonToPlace;
  me: string;
  onPlace: (accountId: string, role: PlaceRole) => Promise<PlacementRefusal | null>;
  onCancel: () => void;
}) {
  const name = personName(person);
  // The account choices are read only once this question is open: a closed
  // picker starts no catalog read (tie.tsx).
  const feed = useAccountOptionsFeed();
  const accounts = useMemo(() => placeableAccounts(feed.accounts), [feed.accounts]);
  const [accountId, setAccountId] = useState("");
  const [role, setRole] = useState<PlaceRole>(() => startingRole(person.role));
  const [refusal, run] = useAskAct();
  const account = accounts.find((a) => a.id === accountId) ?? null;

  // Developer is offered only for an account the reader owns; with Developer
  // chosen, an account somebody else owns cannot be chosen. Before an account
  // is chosen Developer can be, and then only accounts the reader owns can.
  const developerOffered = account === null || ownsAccount(account, me);
  const roles: RoleChoice[] = accountRoleChoices.map((choice) =>
    choice.value === "developer" ? { ...choice, disabled: !developerOffered, reason: DEVELOPER_HINT } : choice,
  );
  const unavailable = (candidate: (typeof accounts)[number]) => role === "developer" && !ownsAccount(candidate, me);
  const settled = feed.state === "live" || feed.state === "degraded";

  let picker: ReactNode;
  if (accounts.length > 0) {
    picker = (
      <AccountPicker
        id={`placement-account-${person.id}`}
        label="Account"
        value={accountId}
        onChange={setAccountId}
        accounts={accounts}
        required
        requiredLabel="Choose an account"
        optionState={(candidate) => ({ disabled: unavailable(candidate), hint: ownsAccount(candidate, me) ? "You own it" : "" })}
      />
    );
  } else if (feed.error !== "") {
    picker = <Notice tone="error" sentence="The client accounts could not be read." detail={feed.error} />;
  } else if (settled) {
    picker = <Caption>There is no active client account to place them in.</Caption>;
  } else {
    picker = <InlineSkeleton label="Loading client accounts" />;
  }

  return (
    <AskFrame
      label={`Place ${name} in a client account`}
      question={account === null ? "" : clientQuestion(person, account, role, me)}
      refusal={refusal}
      act={account === null ? null : { label: "Place", tone: "primary", busyLabel: "Placing…", run: () => run(() => onPlace(account.id, role)) }}
      onCancel={onCancel}
    >
      <Field label="Account">{picker}</Field>
      <Field label="Role">
        <RoleSelect label="Role" value={role} options={roles} onChange={(next) => setRole(next as PlaceRole)} />
      </Field>
    </AskFrame>
  );
}

function DeactivateAsk({ person, onDeactivate, onCancel }: {
  person: PersonToPlace;
  onDeactivate: (reason: string) => Promise<PlacementRefusal | null>;
  onCancel: () => void;
}) {
  const name = personName(person);
  const [reason, setReason] = useState("");
  const [refusal, run] = useAskAct();
  const given = reason.trim();
  return (
    <AskFrame
      label={`Deactivate ${name}`}
      question={deactivateQuestion(person)}
      refusal={refusal}
      // A deactivation carries its reason (the person's page shows it beside
      // "Deactivated"), so the act stands once one is given.
      act={given === "" ? null : { label: "Deactivate", tone: "danger", busyLabel: "Deactivating…", run: () => run(() => onDeactivate(given)) }}
      onCancel={onCancel}
    >
      <Field label="Reason">
        <Input id={`placement-reason-${person.id}`} label="Reason" value={reason} onChange={setReason} placeholder="Why they are being deactivated" />
      </Field>
    </AskFrame>
  );
}
