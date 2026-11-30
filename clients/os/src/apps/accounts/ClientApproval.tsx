import { useMemo, useState, type ReactNode } from "react";

import { useSessionIfPresent } from "../../chrome/access";
import { useReading, type Reading } from "../../cluster/reading";
import { Button, Caption, ContentSkeleton, Details, DetailsSection, Fact, Facts, Head, Notice, RecordList, RecordRow } from "../../kit";
import { ActionBar, type Act, type ActionBarTone } from "../../kit/ActionBar";
import { PageHelp } from "../../kit/pageHelp";
import { useOsConnection } from "../../live/connection";
import { holds } from "../../system/roles";
import {
  APPROVAL_RESOURCE,
  accountName,
  approvalPlanFromRows,
  completedOn,
  ownerSentence,
  personName,
  placeLine,
  planChanges,
  runQuestion,
  type ApprovalAccount,
  type ApprovalPerson,
  type ApprovalPlan,
} from "./approvalPlan";

// ACCOUNTS > CLIENT APPROVAL (client approval design 2026-11-28, step 1): the
// one-time pass that makes the places primary people already have in client
// accounts count, previewed and run by the cluster owner. The engine decides
// and writes (component/memql/client_boundary_pass.go); this section reads the
// preview and runs it.
//
// THE OWNER'S, BY SEED. The section requires `read app:accounts/approval` and
// both calls `execute` on it, seeded on the owner role alone, and their
// handlers also require the owner's own session and stored role. A person who
// reaches the section anyway (an old link, a part withdrawn) is told who runs
// it, and nothing is read for them.
//
// WHAT FOLLOWS THE STATE (DESIGN.md rule 12): one action bar. Before the run
// it offers Run client approval, whose confirmation, asked in the bar,
// restates the counts. A plan that changes nothing still offers it, because
// the run is what records that the installation was looked at. A blocked plan
// says its sentence and offers nothing; after the run there is nothing left to
// do, and the bar says when it was done.
//
// WHAT A RUN DID IS ITS OWN ANSWER, not the preview read again: the run decides
// once more under its locks and answers what it wrote, which can differ from
// the preview when rows changed in between. It stays on screen until the page
// is left; from then on a visit reads the preview, which answers the date.
//
// NOT LIVE. The plan is a decision over the whole installation, which no event
// carries, so it is read when the section opens, like the Accounts ledger.

/** Who runs it, for a person the section is not for. */
const NOT_YOURS = "The cluster owner runs client approval.";

export function ClientApprovalSection() {
  const session = useSessionIfPresent();
  const epoch = session?.accessEpoch ?? 0;
  const allowed = useMemo(() => holds("read", APPROVAL_RESOURCE) && holds("execute", APPROVAL_RESOURCE), [epoch]);
  if (!allowed) {
    return (
      <div className="os-app-stack">
        <Head title="Client approval" />
        <Notice sentence={NOT_YOURS} />
      </div>
    );
  }
  return <ClientApprovalPage me={session?.access?.userId ?? ""} />;
}

function ClientApprovalPage({ me }: { me: string }) {
  const connection = useOsConnection();
  const query = connection?.query ?? null;
  const read = useMemo(() => {
    if (query === null) return null;
    return async (signal: AbortSignal) => approvalPlanFromRows((await query.clientApprovalPreview({}, { signal })).rows());
  }, [query]);
  const reading = useReading<ApprovalPlan>("accounts:clientApproval", read);
  // What this page's run answered. Null until a run here succeeded.
  const [ran, setRan] = useState<ApprovalPlan | null>(null);
  const [asking, setAsking] = useState(false);
  const [running, setRunning] = useState(false);
  const [refusal, setRefusal] = useState("");
  const plan = ran ?? reading.value;

  async function run(): Promise<boolean> {
    if (query === null) return false;
    setRunning(true);
    setRefusal("");
    try {
      setRan(approvalPlanFromRows((await query.clientApprovalRun({ confirm: "run" })).rows()));
      return true;
    } catch (err: unknown) {
      // In the engine's words. The preview is read again, because a refusal
      // can mean the rows moved (another node ran it, the owner changed), and
      // the page must not go on offering a plan that is no longer the one.
      setRefusal(err instanceof Error ? err.message : String(err));
      reading.reread();
      return false;
    } finally {
      setAsking(false);
      setRunning(false);
    }
  }

  let state = "";
  let tone: ActionBarTone = "none";
  const acts: Act[] = [];
  if (running) {
    state = "Running";
    tone = "busy";
  } else if (plan !== null && plan.blocked !== "") {
    state = "Cannot run";
    tone = "paused";
  } else if (plan !== null && plan.done) {
    const on = completedOn(plan);
    state = on === "" ? "Done" : `Done on ${on}`;
    tone = "live";
  } else if (ran !== null) {
    state = "Done";
    tone = "live";
  } else if (plan !== null) {
    state = "Not run";
    if (asking) {
      acts.push({ label: "Cancel", text: true, onAct: () => setAsking(false) });
      acts.push({ label: "Run client approval", tone: "primary", onAct: () => run() });
    } else {
      acts.push({ label: "Run client approval", tone: "primary", onAct: () => setAsking(true) });
    }
  }

  return (
    <section className="os-action-pane" aria-label="Client approval">
      <div className="os-action-body os-app-stack">
        <Head title="Client approval" />
        <PageHelp title="Client approval">
          <p>A primary person reaches a client account only once that account has added them. Client approval readies what already exists for that, once: a client account owned by a primary developer or admin, or by nobody, moves to you, and its previous owner stays in it as a Developer; a place a primary person already holds in a client account starts to count, at the role it holds; and a primary person who built something in a client account and has no place there is placed as a Developer.</p>
          <p>Nobody the account removed is put back, and nothing anybody built changes owner. A client account's own owner is told who from the primary side is in their account, and can remove any of them.</p>
        </PageHelp>
        <Body plan={plan} ran={ran !== null} reading={reading} me={me} />
        {refusal === "" ? null : <Notice tone="error" sentence="Client approval was not run." detail={refusal} />}
      </div>
      <ActionBar state={state} tone={tone} acts={acts} live>
        {asking && !running && plan !== null ? <span className="os-actbar-confirm">{runQuestion(plan, me)}</span> : null}
      </ActionBar>
    </section>
  );
}

function Body({ plan, ran, reading, me }: {
  plan: ApprovalPlan | null;
  ran: boolean;
  reading: Reading<ApprovalPlan>;
  me: string;
}) {
  if (plan === null) {
    if (reading.state === "failed") {
      return (
        <Notice tone="error" sentence="Client approval could not be read." detail={reading.error}>
          <Button onClick={reading.reread}>Try again</Button>
        </Notice>
      );
    }
    if (reading.state === "unread") return <Notice sentence="Client approval loads when the cluster connects." />;
    return <ContentSkeleton kind="detail" label="Loading client approval" />;
  }
  if (plan.blocked !== "") return <Notice tone="warn" sentence={plan.blocked} />;
  if (plan.done) return <Details><InNoAccount people={plan.inNoAccount} past /></Details>;
  const opening = ran
    ? planChanges(plan) ? "This is what client approval did." : "Client approval changed nothing."
    : planChanges(plan)
      ? "Client approval has not been run, so primary people reach only the client accounts they own or were added to."
      : "Client approval has not been run, and nothing would change: running it records that this cluster was looked at.";
  return (
    <>
      <Caption>{opening}</Caption>
      {/* One Details, so every block's facts share one label column. */}
      <Details>
        {plan.accounts.map((account) => <AccountBlock key={account.accountId} account={account} me={me} past={ran} />)}
        <InNoAccount people={plan.inNoAccount} past={ran} />
      </Details>
    </>
  );
}

/** One account where something changes: its facts, the owner change first. */
function AccountBlock({ account, me, past }: { account: ApprovalAccount; me: string; past: boolean }) {
  const owner = ownerSentence(account, me, past);
  return (
    <DetailsSection title={accountName(account)}>
      <Facts>
        {owner === "" ? null : <Fact label="Owner" value={owner} />}
        {account.counted.length > 0 ? (
          <Fact label={past ? "Started to count" : "Starts to count"} value={<Lines lines={account.counted.map((place) => [place.id, placeLine(place)])} />} />
        ) : null}
        {account.placed.length > 0 ? (
          <Fact label="Placed as Developer" value={<Lines lines={account.placed.map((p) => [p.id, personName(p)])} />} />
        ) : null}
        {account.told !== null ? <Fact label={past ? "Told" : "Will be told"} value={personName(account.told)} /> : null}
      </Facts>
    </DetailsSection>
  );
}

/** Several short values in one fact, one to a line. */
function Lines({ lines }: { lines: readonly (readonly [string, string])[] }): ReactNode {
  return <>{lines.map(([key, line]) => <div key={key}>{line}</div>)}</>;
}

/** The primary people the run leaves, or left, in no client account. */
function InNoAccount({ people, past }: { people: readonly ApprovalPerson[]; past: boolean }) {
  if (people.length === 0) return null;
  return (
    <DetailsSection title="In no client account">
      <Caption>
        {past
          ? "These primary people reach no client account until one adds them."
          : "Afterwards these primary people reach no client account until one adds them."}
      </Caption>
      <RecordList as="ul" label="Primary people in no client account">
        {people.map((p) => <li key={p.id}><RecordRow name={personName(p)} secondary={p.email} /></li>)}
      </RecordList>
    </DetailsSection>
  );
}
