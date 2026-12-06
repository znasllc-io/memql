import { GoalPlanReview, isGoalExecutionApproval } from "./GoalPlanReview";
import { approvalLabel, approvalMatches, isFailureQuestion, isRepositoryReview } from "./approvalSearch";
export { isFailureQuestion } from "./approvalSearch";
import { LoadMore } from "../../kit/LoadMore";
import { useDebouncedValue } from "../../logs/useDebouncedValue";
import { useApprovalDirectory, useWorkRecord, useRunRecords } from "./useNexusDirectory";
import { ROUTING_REVIEW } from "./useNexus";
import { useConstructRecord } from "./useAutomations";
import { procedureFromRow } from "./ladder";
import { isReportingFailure } from "./outcomeRecovery";
import { useEffect, useId, useMemo, useState, useSyncExternalStore, type ReactNode } from "react";
import type { LiveSnapshot, Row } from "@znasllc-io/memql-sdk-core/client";

import {
  Caption,
  Button,
  ChoiceStack,
  Check,
  Chip,
  CopyValue,
  Fact,
  Facts,
  Field,
  Head,
  Input,
  LiveList,
  Notice,
  Panel,
  Refine,
  RecordList,
  RecordRow as KitRow,
  listCount,
  Subhead,
  TextArea,
  formatFreshness,
  formatMoment,
  useLiveView,
  useNow,
  type LiveListSource,
} from "../../kit";
import { useOsConnection } from "../../live/connection";
import { ActionBar, type Act } from "../../kit/ActionBar";
import type { DecideApprovalState } from "./actions";
import { computerPermission, computerSessionAccess, executionDestinationChange, permissionRememberLabel } from "./computerPermissions";
import { ComputerPermissionsPage } from "./ComputerPermissionsPage";
import {
  appWord,
  procedureTitle,
  promotionSubject,
  promotionTargetWords,
  PROCEDURE_PROMOTION,
  type ProcedureRow,
  type PromotionSubject,
} from "./ladder";
import { BindingCounts } from "./ProcedurePage";
import {
  approvalFingerprint,
  approvalFromRow,
  approvalIsPending,
  approvalSubjectLine,
  idTail,
  runTitle,
  runFromRow,
  type ApprovalRow,
  type RunRow,
} from "./rows";
import {
  approvalDecidedNext,
  approvalKindMeaning,
  approvalParksARun,
  approvalRejectMeaning,
  decisionWord,
} from "./words";

// APPROVALS: the inbox, and the reason this app exists at all.
//
// ===========================================================================
// A PARKED RUN IS STUCK UNTIL SOMEBODY ACTS HERE
// ===========================================================================
// Every human gate in the work spine is one `v1:work:approval` row -- a side
// effect, a scope elevation, a budget ceiling, a skill mint, a question, a
// proposed repair -- and the run that raised it does not move until it is
// decided. The design record is explicit about what the old planner got wrong:
// its human gates were canvas cards on a cognition space, and an engine-only
// cluster registers no canvas concept, so those approvals were ALREADY
// invisible. This surface is the fix, and it is the most important thing in
// this app.
//
// ===========================================================================
// READ, THEN DECIDE -- WHICH IS WHY IT IS NOT A ROW OF APPROVE BUTTONS
// ===========================================================================
// A one-click approve in a list is the obvious design and it is wrong here.
// An approval is a decision about a SPECIFIC artifact -- `artifactHash` is
// over the exact command, patch, message or draft -- and the builtin refuses a
// decision whose artifact moved since it was raised. So the inbox is a triage
// list (kind, what it wants, which run, how long it has waited) and the
// decision is made beside the evidence, on one bar (rules 11 and 12).
//
// The classifier's evidence -- tier, reason, rule id, source -- is rendered in
// the DATA VOICE and never paraphrased. It is the only account of WHY this was
// asked rather than allowed, and a friendlier sentence would drop the rule id
// that tells somebody where to change the policy.

export interface ApprovalsSectionProps {
  approvals?: LiveListSource<Row> | null;
  runs: readonly RunRow[];
  decide: DecideApprovalState;
  selectedApprovalId: string;
  onSelectApproval: (approvalId: string) => void;
  onOpenRun: (runId: string) => void;
  onAnswerInAsk?: (runId: string) => void;
  onDiscussInAsk?: (approvalId: string) => void;
  /**
   * The learned procedures, so a promotion can name the procedure it would
   * move -- and its parameters by the goal inputs that bind them. Empty until
   * the catalog is read; the card then says what the approval itself carries.
   */
  procedures?: readonly ProcedureRow[];
  onOpenProcedure?: (constructId: string) => void;
}

const EMPTY_APPROVALS: LiveSnapshot<Row> = { rows: [], state: "disconnected", error: "", version: 0 };

export function ApprovalsSection({
  approvals: suppliedApprovals,
  runs: suppliedRuns,
  decide,
  selectedApprovalId,
  onSelectApproval,
  onOpenRun,
  onAnswerInAsk,
  onDiscussInAsk,
  procedures: suppliedProcedures = [],
  onOpenProcedure,
}: ApprovalsSectionProps) {
  const [search, setSearch] = useState("");
  const query = useDebouncedValue(search, 200);
  const directory = useApprovalDirectory(query, suppliedApprovals === undefined);
  const approvals = suppliedApprovals === undefined ? directory.source : suppliedApprovals;
  const selectedFeed = useWorkRecord("approval", suppliedApprovals === undefined ? selectedApprovalId : "");
  const visibleRuns = useRunRecords(suppliedApprovals === undefined ? directory.snapshot.rows.map(row => approvalFromRow(row).runId) : []);
  const runs = useMemo(() => [...new Map([...suppliedRuns, ...visibleRuns.snapshot.rows.map(runFromRow)].map(run => [idTail(run.id), run])).values()], [suppliedRuns, visibleRuns.snapshot]);
  const [choice, setChoice] = useState("");
  const [choices, setChoices] = useState<string[]>([]);
  const [freeText, setFreeText] = useState("");
  const [rememberPermission, setRememberPermission] = useState(false);
  const [showPermissions, setShowPermissions] = useState(false);
  const now = useNow(15_000);
  const connection = useOsConnection();
  const [olderRun, setOlderRun] = useState<RunRow | null>(null);
  const [olderRunError, setOlderRunError] = useState("");
  const [runReadAttempt, setRunReadAttempt] = useState(0);
  const listSnapshot = useSyncExternalStore(
    useMemo(() => approvals ? approvals.subscribe.bind(approvals) : () => () => {}, [approvals]),
    () => approvals?.snapshot ?? EMPTY_APPROVALS,
  );

  const selectedPending = listSnapshot.rows.find(row => idTail(String(row.id ?? "")) === idTail(selectedApprovalId));
  const snapshot = selectedApprovalId && suppliedApprovals === undefined && !(selectedFeed.snapshot.state === "seeding" && selectedPending) ? selectedFeed.snapshot : listSnapshot;
  const viewKey = `approvals:${query.trim().toLowerCase()}`;
  const view = useLiveView<Row, ApprovalRow>(approvals, viewKey, (rows) => {
    const needle = query.trim().toLowerCase();
    const projected = rows
      .map(approvalFromRow)
      .filter((approval) => approval.id !== "")
      .filter(approvalIsPending)
      .filter((approval) => approvalMatches(approval, needle));
    // OLDEST FIRST, WHICH IS THE OPPOSITE OF EVERY OTHER LIST IN THIS APP.
    // A queue is answered from the front: the approval that has waited longest
    // is the run that has been stopped longest, and burying it under this
    // morning's arrivals is how a run waits a week. There is deliberately no
    // sort control -- a queue with a newest-first option is a queue somebody
    // can accidentally read backwards.
    projected.sort((a, b) => (a.requestedAt || a.createdAt).localeCompare(b.requestedAt || b.createdAt));
    return projected;
  });

  // A deep link still opens when the list's retained search excludes it.
  // Subscribe here too: the list unmounts while its detail is open.
  const selected = snapshot.rows.map(approvalFromRow).find((a) => idTail(a.id) === idTail(selectedApprovalId)) ?? null;
  const procedureFeed = useConstructRecord(selected ? promotionSubject(selected)?.constructId ?? "" : "");
  const procedures = procedureFeed.snapshot.rows.length ? procedureFeed.snapshot.rows.map(procedureFromRow) : suppliedProcedures;
  const lapsed = selected !== null && selected.expiresAt !== "" && Date.parse(selected.expiresAt) <= now.getTime();
  const runsById = useMemo(() => {
    const byId = new Map<string, RunRow>();
    for (const run of runs) byId.set(idTail(run.id), run);
    return byId;
  }, [runs]);
  // The run feed is paged, but pending approvals are not. Resolve only the
  // selected request's missing run; live summaries still take precedence.
  const selectedLiveRun = selected ? runsById.get(idTail(selected.runId)) : undefined;
  const missingRunId = selected && !selectedLiveRun ? selected.runId : "";
  useEffect(() => {
    if (!missingRunId || !connection?.query) return;
    const controller = new AbortController();
    setOlderRunError("");
    void connection.query.workRunSummaryForOwner({ runId: missingRunId }, { signal: controller.signal })
      .then(result => {
        if (controller.signal.aborted) return;
        const row = result.rows()[0];
        setOlderRun(row && idTail(String(row.id ?? "")) === idTail(missingRunId) ? runFromRow(row) : null);
      }).catch(() => {
        if (!controller.signal.aborted) { setOlderRun(null); setOlderRunError("Could not check this work. Try again."); }
      });
    return () => controller.abort();
  }, [connection, missingRunId, selected?.artifactHash, decide.deciding, runReadAttempt]);
  const selectedRun = selectedLiveRun ?? (selected && olderRun && idTail(olderRun.id) === idTail(selected.runId) ? olderRun : undefined);
  const savedApprovalResume = decide.approvalResumes[idTail(selectedApprovalId)];
  const savedRun = savedApprovalResume ? runsById.get(idTail(savedApprovalResume.runId)) : undefined;
  // A release on another replica, cancellation or a different gate makes a
  // locally held retry obsolete as soon as its run summary arrives.
  const approvalResume = savedApprovalResume && (!savedRun || runWaitsForApproval(savedRun, savedApprovalResume.approvalId) || savedApprovalResume.outcomeRecovery && abandonedReportingRun(savedRun, savedApprovalResume.approvalId)) ? savedApprovalResume : undefined;
  const permissionReview = decide.permissionReviews[idTail(selectedApprovalId)];
  const canDecide = selected !== null && selected.decision === "" && !lapsed && !savedApprovalResume && !permissionReview;

  // A decided approval leaves the pending feed, but a run whose release failed
  // still names it. Recover its exact receipt after reopening the app, too.
  const recoveryIds = snapshot.state === "live" ? [...new Set([
    ...runs.filter(run => run.status === "abandoned" && run.errorCode === "run_abandoned" && !run.cancelRequested && run.humanResumeId).map(run => run.humanResumeId!),
    ...runs.filter(run => run.status === "waiting" && !run.cancelRequested && run.waitingOnKind === "approval")
      .map(run => run.waitingOnSubject)
      .filter(id => id && !snapshot.rows.some(row => {
        const approval = approvalFromRow(row);
        return idTail(approval.id) === idTail(id) && approvalIsPending(approval);
      })),
    ...(selectedApprovalId && (!selected
      || (selected.decision === "approved" && (selected.kind === "scopeElevation" || isGoalExecutionApproval(selected)))
      || (selected.kind === "feedback" && (selected.subject?.progressLimit === true || isReportingFailure(selected.subject)) && selected.decision === "answered")) ? [selectedApprovalId] : []),
  ])].sort().join("\n") : "";
  useEffect(() => {
    if (!recoveryIds) return;
    const controller = new AbortController();
    // History can span many pages. Bound recovery to one owner-read chain at
    // a time instead of opening a request for every retained waiting run.
    void (async () => {
      for (const id of recoveryIds.split("\n")) {
        if (controller.signal.aborted) break;
        await decide.readApprovalResume(id, controller.signal);
      }
    })();
    return () => controller.abort();
  }, [recoveryIds, decide.readApprovalResume, decide.deciding]);

  // A different approval is a different question. Clearing the draft answer on
  // selection is what stops an option picked for one question being sent as
  // the answer to another -- which the artifact hash would not catch, because
  // both artifacts are intact.
  useEffect(() => {
    // The feed removing a decided row is not a different question. Keep a
    // draft and any resume error while its response is still in flight.
    if (selectedApprovalId !== "" && selected === null) return;
    setChoice("");
    setChoices([]);
    setFreeText("");
    setRememberPermission(false);
    setShowPermissions(false);
    decide.reset();
    // A changed artifact also needs a fresh choice, including remembered access.
  }, [selectedApprovalId, selected?.artifactHash]);

  const goalPlan = selected !== null && isGoalExecutionApproval(selected);
  const isFeedback = selected?.kind === "feedback";
  const failure = selected !== null && isFailureQuestion(selected);
  const permission = !failure && selected?.kind === "scopeElevation" ? computerPermission(selected.subject) : null;
  const destination = selected?.kind === "scopeElevation" ? executionDestinationChange(selected.subject) : null;
  const invalidPermission = !failure && selected?.kind === "scopeElevation" && ((selected.subject?.executionDestination !== undefined && !destination) || (selected.subject?.computerPermission !== undefined && permission === null) || computerSessionAccess(selected.subject) === null);
  const permissionMode = rememberPermission && permission?.allowedModes.includes("always") ? "always" : "once";
  const answerInAsk = !failure && isFeedback && ["text", "choice", "multi"].includes(String(selected?.subject?.kind)) && onAnswerInAsk;
  const hasOptions = (selected?.options.length ?? 0) > 0;
  const answerReady = isFeedback
    ? hasOptions
      ? selected?.subject?.kind === "multi" ? choices.length > 0 : choice !== ""
      : freeText.trim() !== ""
    : true;

  // Expiry removes the permission decision, not the person's route back to
  // the work it parked. Ask revalidates guidance against the owned checkpoint.
  const canDiscussExpiredScope = selected !== null && selected.decision === "" && lapsed
    && selected.kind === "scopeElevation" && !failure && selectedRun !== undefined
    && runWaitsForApproval(selectedRun, selected.id);

  const runReadError = missingRunId && permission && (lapsed || permissionReview) ? olderRunError : "";
  const acts: Act[] = [];
  if (runReadError) {
    acts.push({ label: "Try again", tone: "primary", onAct: () => setRunReadAttempt(attempt => attempt + 1) });
  } else if (approvalResume?.permissionAnswer && ["expired", "revoked"].includes(permissionReview ?? "")) {
    acts.push({ label: "Review again", tone: "primary", busy: decide.deciding === idTail(approvalResume.approvalId),
      onAct: () => { void decide.refreshPermission(approvalResume.approvalId); } });
  } else if (approvalResume) {
    acts.push({ label: approvalResume.feedbackAnswer?.value === "abandon" ? "Stop saved work" : "Resume work", tone: "primary", busy: decide.deciding === idTail(approvalResume.approvalId),
      onAct: () => { void decide.decide(approvalResume.approvalId, approvalResume.feedbackAnswer ? "answered" : "approved", approvalResume.feedbackAnswer ?? approvalResume.permissionAnswer ?? (approvalResume.goalDigest ? { planDigest: approvalResume.goalDigest } : undefined), undefined, !!approvalResume.feedbackAnswer); } });
  } else if (selected && permission && selected.decision === "" && selectedRun && runWaitsForApproval(selectedRun, selected.id) && (lapsed || permissionReview)) {
    if (onDiscussInAsk && selected.kind !== "budget") acts.push({ label: "Discuss in Ask", text: true, onAct: () => onDiscussInAsk(selected.id) });
    if (lapsed || permissionReview === "review" || permissionReview === "expired") acts.push({ label: "Review again", tone: "primary", busy: decide.deciding === idTail(selected.id), onAct: () => { void decide.refreshPermission(selected.id); } });
  } else if (selected !== null && canDecide) {
    if (onDiscussInAsk && selected.kind !== "budget") acts.push({ label: "Discuss in Ask", text: true, onAct: () => onDiscussInAsk(selected.id) });
    if (selected.kind === "budget") {
      acts.push({ label: "Stop here", onAct: () => { void decide.decide(selected.id, "rejected"); } });
    } else if (failure) {
      for (const value of ["abandon", "retry"]) {
        acts.push({
          label: value === "retry" ? selected.options.find(option => option.value === value)!.label : "Abandon",
          tone: value === "retry" ? "primary" : undefined,
          busy: decide.deciding === idTail(selected.id),
          onAct: () => { void decide.decide(selected.id, "answered", { value }); },
        });
      }
    } else if (answerInAsk) {
      if (!onDiscussInAsk) acts.push({ label: "Answer in Ask", tone: "primary", onAct: () => answerInAsk(selected.runId) });
    } else if (isFeedback) {
      if (answerReady) {
        acts.push({
          label: "Send answer",
          tone: "primary",
          busy: decide.deciding === idTail(selected.id),
          onAct: () => {
            void decide.decide(selected.id, "answered", answerPayload(selected, choice, freeText, choices), undefined, selected.subject?.progressLimit === true);
          },
        });
      }
    } else if (!goalPlan) {
      const labels = decisionLabels(selected);
      // A DECIDED PROMOTION MOVES THE LADDER ON ITS OWN: the procedure is a
      // feed, so its page and its row follow the answer without a re-read.
      const documentReview = selected.subject?.reviewType === "library-document"
        ? { requestId: String(selected.subject.requestId), proposalHash: selected.artifactHash } : undefined;
      const decideIt = (decision: "approved" | "rejected") => {
        const answer = decision === "approved"
          ? permission ? { permissionMode, permissionHash: selected.artifactHash } : undefined
          : isRepositoryReview(selected) && freeText.trim() ? { reason: freeText.trim() } : undefined;
        void decide.decide(selected.id, decision, answer, documentReview).then((decided) => {
          // A ROUTING REVIEW IS NOBODY'S OWN, and row admission sends its
          // update to cluster owners only: a developer would go on seeing it
          // waiting. So the inbox and the open review read it again.
          if (decided && selected.kind === ROUTING_REVIEW) {
            directory.routingReviews.reseed();
            selectedFeed.reseed();
          }
        });
      };
      acts.push({
        label: labels.reject,
        busy: decide.deciding === idTail(selected.id),
        ariaLabel: isRepositoryReview(selected) ? "Decline this repository change" : `${labels.reject === "Reject" ? "Reject this" : labels.reject}: ${approvalRejectMeaning(selected.kind)}`,
        onAct: () => decideIt("rejected"),
      });
      if (answerReady && !invalidPermission) acts.push({
        label: permission ? permissionMode === "always" ? "Always allow" : "Allow once" : labels.approve,
        tone: "primary",
        busy: decide.deciding === idTail(selected.id),
        onAct: () => decideIt("approved"),
      });
    }
  } else if (canDiscussExpiredScope && selected && onDiscussInAsk) {
    acts.push({ label: "Discuss in Ask", text: true, onAct: () => onDiscussInAsk(selected.id) });
  }

  const showingDetail = selectedApprovalId !== "";
  const back = () => onSelectApproval("");
  const resumable = Object.values(decide.approvalResumes).filter(receipt => {
    const run = runsById.get(idTail(receipt.runId));
    if (run && !runWaitsForApproval(run, receipt.approvalId) && !(receipt.outcomeRecovery && abandonedReportingRun(run, receipt.approvalId))) return false;
    const title = run ? runTitle(run) : "Approved request";
    return search.trim() === "" || title.toLowerCase().includes(search.trim().toLowerCase());
  });

  if (showPermissions) return <ComputerPermissionsPage approvalVersion={snapshot.version} onBack={() => setShowPermissions(false)} />;

  return (
    <div className="os-nexus-approvals">
      {showingDetail ? <Head
        title={selected ? approvalLabel(selected) : "Approval"}
        back={{ label: "Approvals", onSelect: back }}
        breadcrumbs={[{ label: "Approvals", onSelect: back }, { label: selected ? approvalLabel(selected) : "Approval" }]}
      /> : <Head title="Approvals" meta={listCount(view?.snapshot) === undefined ? undefined : `${(view?.snapshot.rows.length ?? 0) + resumable.length} shown`}>
        <Button tone="quiet" onClick={() => setShowPermissions(true)}>Saved permissions</Button>
        <Refine search={search} onSearch={setSearch} placeholder="Kind, question or reason" label="Search your approvals" />
      </Head>}

      <div className="os-nexus-approval-content">
        {!showingDetail ? <>
          {resumable.length > 0 ? <RecordList label="Work ready to resume">
            {resumable.map(receipt => <KitRow key={receipt.approvalId}
              name={runsById.has(idTail(receipt.runId)) ? runTitle(runsById.get(idTail(receipt.runId))!) : "Approved request"}
              secondary="Approved; work has not resumed."
              onOpen={() => onSelectApproval(receipt.approvalId)} />)}
          </RecordList> : null}
          <LiveList<ApprovalRow>
          source={view}
          label="Approvals waiting for you"
          rowId={(approval) => approval.id}
          fingerprint={approvalFingerprint}
          emptyText={resumable.length > 0 ? "No other approvals are waiting." : search.trim() === "" ? "Nothing needs your input." : "No approval matches that."}
          renderRow={(approval) => <ApprovalLine
            approval={approval}
            run={runsById.get(idTail(approval.runId)) ?? null}
            now={now}
            onOpen={() => onSelectApproval(approval.id)}
          />}
        />{suppliedApprovals === undefined ? <LoadMore feed={directory} /> : null}</> : <>
          {snapshot.error ? <Notice tone="error" sentence="Could not refresh this approval." detail={snapshot.error} />
            : snapshot.state === "disconnected" || snapshot.state === "degraded" ? <Notice tone="warn" sentence="Not connected to live approvals." next="This is the last known state." /> : null}
          {selected === null ? <Notice tone="info" sentence={approvalResume ? "This request was approved. Resume this work when you are ready." : snapshot.state === "seeding" ? "Loading this approval." : snapshot.state === "live" && !snapshot.error ? "This approval is no longer waiting." : "This approval is unavailable."} next="Back returns to your approvals." />
            : goalPlan && !selected.decision ? <GoalPlanReview approval={selected} disabled={!canDecide || snapshot.state !== "live" || !!snapshot.error} />
            : answerInAsk ? <p className="os-nexus-approval-ask">{selected.question}</p>
            : <ApprovalDetail
              approval={selected}
              canDecide={canDecide}
              run={runsById.get(idTail(selected.runId)) ?? null}
              choices={choices}
              onChoices={setChoices}
              choice={choice}
              onChoice={setChoice}
              freeText={freeText}
              onFreeText={setFreeText}
              onOpenRun={onOpenRun}
              procedures={procedures}
              onOpenProcedure={onOpenProcedure}
              rememberPermission={rememberPermission}
              onRememberPermission={setRememberPermission}
            />}
        </>}
      </div>

      {approvalResume ? <ActionBar state={permissionReview ? "Review needed" : "Approved"} detail={permissionReview ? "Review access before continuing." : "Continue using the decision already recorded."} tone="paused" acts={acts}>
        {decide.error || approvalResume.error ? <span className="os-nexus-act-error os-mono" role="alert">{decide.error || approvalResume.error}</span> : null}
      </ActionBar> : selected === null ? decide.error ? <Notice tone="error" sentence="This request could not be completed." detail={decide.error} /> : null : (
        <ActionBar
          state={selected.decision === "" && lapsed ? "Lapsed" : approvalDecisionWord(selected)}
          detail={selected.decision !== "" ? approvalDecisionNext(selected)
            : lapsed ? "This request has expired."
            : failure ? "Retry resumes saved work. Abandon stops this run."
            : invalidPermission ? "This permission request cannot be read."
            : destination?.to === "workbench" ? "Allows this goal to use the Workbench until the request expires."
            : permission ? permissionMode === "always" ? "Saves this permission until you revoke it." : "Allows one use of the requested operation."
            : selected.kind === "scopeElevation" ? "Allows access for this work until the request expires."
            : answerInAsk ? undefined
            : isFeedback && !answerReady ? hasOptions ? "Pick an answer above to send it." : "Write an answer above to send it."
            : isRepositoryReview(selected) ? "Your decision applies only to the requested scope."
            : selected.kind === PROCEDURE_PROMOTION ? undefined : approvalKindMeaning(selected.kind)}
          tone={canDecide ? "paused" : "none"}
          acts={acts}
        >
          {decide.error || runReadError ? <span className="os-nexus-act-error os-mono" role="alert">{decide.error || runReadError}</span> : null}
        </ActionBar>
      )}
    </div>
  );
}

function abandonedReportingRun(run: RunRow, approvalId: string): boolean {
  return run.status === "abandoned" && run.errorCode === "run_abandoned" && !run.cancelRequested && idTail(run.humanResumeId ?? "") === idTail(approvalId);
}

function runWaitsForApproval(run: RunRow, approvalId: string): boolean {
  return run.status === "waiting" && !run.cancelRequested && run.waitingOnKind === "approval" && idTail(run.waitingOnSubject) === idTail(approvalId);
}

/**
 * The `answer` object a feedback decision carries.
 *
 * `answer` is declared `object` on both the concept and the builtin, and epic
 * A2 owns the executor that reads it -- so its INNER shape is not pinned by
 * anything this window can read. A chosen option sends `{value, label}`,
 * which is exactly the member the approval itself offered, so the engine is
 * handed back its own vocabulary rather than one invented here. A free-text
 * answer sends `{text}`, which is the only honest name for what somebody
 * typed into a question with no options.
 *
 * This is the one place in the app that guesses at a contract, and it is
 * written down rather than buried: if A2 names those keys differently, this
 * function is the single edit.
 */
export function answerPayload(
  approval: ApprovalRow,
  choice: string,
  freeText: string,
  choices: string[] = [],
): Record<string, unknown> {
  if (approval.subject?.kind === "multi") return { values: choices };
  const option = approval.options.find((o) => o.value === choice);
  if (option !== undefined) return { value: option.value, label: option.label };
  // A CHOICE WHOSE OPTION IS GONE STILL SENDS THE CHOICE. The row can change
  // under an open panel -- a live feed is what this app is built on -- and
  // falling through to the free-text branch would send `{text: ""}`, which
  // the engine accepts (it only checks the map is non-empty) and records as a
  // blank answer to a question somebody did answer.
  if (choice !== "") return { value: choice };
  return { text: freeText.trim() };
}

function ApprovalLine({
  approval,
  run,
  now,
  onOpen,
}: {
  approval: ApprovalRow;
  run: RunRow | null;
  now: Date;
  onOpen: () => void;
}) {
  const waited = approval.requestedAt || approval.createdAt;
  const lapsed = approval.expiresAt !== "" && Date.parse(approval.expiresAt) < now.getTime();
  return (
    <KitRow
      name={<span className="os-nexus-approval-subject">{approvalSubjectLine(approval)}</span>}
      onOpen={onOpen}
      current={approval.decision === "" && !lapsed}
      dim={approval.decision !== "" || lapsed}
      state={approvalLabel(approval)}
      stateTitle={isFailureQuestion(approval) ? "Review the failure and decide whether to retry." : approvalKindMeaning(approval.kind)}
      secondary={approvalContext(approval, run)}
      stateExtra={
        <>
          {lapsed ? <Chip tone="muted">lapsed</Chip> : null}
          <span className="os-caption" title={formatMoment(waited)}>
            {formatFreshness(waited, now)}
          </span>
        </>
      }
    />
  );
}

function ApprovalDetail({
  approval,
  canDecide,
  run,
  choice,
  onChoice,
  choices,
  onChoices,
  freeText,
  onFreeText,
  onOpenRun,
  procedures,
  onOpenProcedure,
  rememberPermission,
  onRememberPermission,
}: {
  approval: ApprovalRow;
  canDecide: boolean;
  run: RunRow | null;
  choice: string;
  choices: string[];
  onChoices: (next: string[]) => void;
  onChoice: (next: string) => void;
  freeText: string;
  onFreeText: (next: string) => void;
  onOpenRun: (runId: string) => void;
  procedures: readonly ProcedureRow[];
  onOpenProcedure?: (constructId: string) => void;
  rememberPermission: boolean;
  onRememberPermission: (remember: boolean) => void;
}) {
  const repositoryReplyId = useId();
  const repositoryReview = isRepositoryReview(approval);
  const statement = typeof approval.subject?.statement === "string" ? approval.subject.statement.trim() : "";
  const repository = typeof approval.subject?.repository === "string" ? approval.subject.repository : "";
  const paths = Array.isArray(approval.subject?.paths) && approval.subject.paths.every(path => typeof path === "string" && path.trim()) ? approval.subject.paths as string[] : [];
  const declineReply = repositoryReview && approval.decision === "rejected" && typeof approval.answer?.reason === "string" ? approval.answer.reason : "";
  const failure = isFailureQuestion(approval);
  const permission = !failure && approval.kind === "scopeElevation" ? computerPermission(approval.subject) : null;
  const destination = approval.kind === "scopeElevation" ? executionDestinationChange(approval.subject) : null;
  const isFeedback = !failure && approval.kind === "feedback";
  const shutDoors = doorsFromSubject(approval);
  const promotion = promotionSubject(approval);
  // The procedure a promotion names, once the catalog holds it -- which is
  // what lets the card call its parameters by their goal inputs and compare
  // the version proposed with the version in the catalog now.
  const promoted =
    promotion === null || promotion.constructId === ""
      ? null
      : (procedures.find((p) => idTail(p.id) === idTail(promotion.constructId)) ?? null);
  // The door report has its OWN panel below, so it is kept out of the generic
  // key/value dump -- where it would render as one line of JSON.stringify and
  // tell a reader nothing they could act on. A generic renderer over a
  // structured subject is how a human gate becomes invisible while remaining
  // technically present. A promotion's subject is the same case: it has a
  // panel of its own, so none of it is dumped here.
  const subjectEntries =
    promotion !== null || isFeedback || failure || approval.kind === "scopeElevation" || approval.kind === "budget"
      ? []
      : Object.entries(approval.subject ?? {}).filter(
          ([key]) => (shutDoors === null || (key !== "doors" && key !== "code"))
            && (approval.kind !== "budget" || (key !== "resumeKind" && key !== "resumeReason" && key !== "continuationId")),
        );

  return (
    <>
      <Panel label="What is being asked">
        <p className="os-nexus-approval-ask">{repositoryReview ? statement || "The requested change was not recorded." : approvalSubjectLine(approval)}</p>
        {/* SAID ONCE: a promotion's question already says what promoting does. */}
        {repositoryReview ? <>
          <Facts>
            <Fact label="Repository" value={repository || "Not recorded"} />
            <Fact label="Requested paths" value={paths.length ? paths.join(", ") : "Not recorded"} />
            {approval.expiresAt ? <Fact label="Approval expires" value={formatMoment(approval.expiresAt)} /> : null}
          </Facts>
          <Caption>{repositoryReviewScope(approval)}</Caption>
        </> : approval.kind === PROCEDURE_PROMOTION || isFeedback || failure || approval.kind === "scopeElevation" ? null : <Caption>{approvalKindMeaning(approval.kind)}</Caption>}
        {failure && typeof approval.subject?.errorMessage === "string" ? <p className="os-nexus-approval-failure">{approval.subject.errorMessage}</p> : null}

        {isFeedback && canDecide ? (
          approval.subject?.kind === "multi" ? (
            <div role="group" aria-label="Your answers">{approval.options.map(option => <Check key={option.value} checked={choices.includes(option.value)} onChange={checked => onChoices(checked ? [...choices, option.value] : choices.filter(value => value !== option.value))}>{option.label}</Check>)}</div>
          ) : approval.options.length > 0 ? (
            <ChoiceStack
              name="work-approval-answer"
              label="Your answer"
              value={choice}
              onChange={onChoice}
              // PROSE, not the data voice: these are answers to a question
              // somebody is being asked, not enum members they will type
              // elsewhere. `ChoiceStack` grew the prop for exactly this.
              voice="prose"
              options={approval.options.map((option) => ({
                value: option.value,
                label: option.label,
              }))}
            />
          ) : (
            <>
              <Subhead>Your answer</Subhead>
              <Input
                id="work-approval-freetext"
                label="Your answer to this question"
                placeholder="Type your answer"
                value={freeText}
                onChange={onFreeText}
              />

            </>
          )
        ) : null}
        {repositoryReview && canDecide ? <div className="os-form" style={{ maxWidth: "34rem" }}>
          <Field label="Reply if declined (optional)">
            <TextArea id={repositoryReplyId} label="Reply if declined (optional)" value={freeText} onChange={onFreeText} />
          </Field>
          <Caption>Your reply is shared with the person who requested this change.</Caption>
        </div> : null}
      </Panel>

      {!failure && destination ? <Panel label="Execution destination"><Facts>
        <Fact label="Selected" value={destination.from === "auto" ? "Auto" : destination.from === "workbench" ? "Workbench" : "Computer"} />
        <Fact label="Use instead" value={destination.to === "workbench" ? "Workbench" : "Computer"} />
        <Fact label="Expires" value={formatMoment(approval.expiresAt)} />
      </Facts><Caption>{destination.to === "workbench" ? "Allows this goal to use the hosted Workbench. Grants no access to your computer." : "Allows this goal to use your computer with the access shown below. Other goals keep their selected destination."}</Caption></Panel> : null}
      {destination?.to === "workbench" ? null : !failure && approval.kind === "scopeElevation" && permission ? <Panel label="Computer access">
        <div className="os-nexus-permission-scope"><Facts>
          <Fact label="Computer" value={permission.machineLabel} />
          <Fact label="Access" value={permission.kind === "directory_read" ? "Read files, list folders and inspect file details" : "Run this exact command"} />
          {permission.kind === "directory_read" ? <Fact label="Directory" value={<CopyValue value={permission.directory!} label="directory" />} /> : <>
            <Fact label="Command" value={<CopyValue value={permission.command!} label="command" />} />
            <Fact label="Working directory" value={<CopyValue value={permission.cwd!} label="working directory" />} />
            <Fact label="Time limit" value={`${permission.timeoutSeconds} seconds`} />
          </>}
        </Facts></div>
        <Caption>{permission.kind === "directory_read" ? "Includes files and folders inside this directory. Does not allow writing files or running commands." : "Applies only to this command, working directory and time limit on this computer."}</Caption>
        {canDecide && permission.allowedModes.includes("always") ? <div className="os-nexus-permission-remember"><Check checked={rememberPermission} onChange={onRememberPermission}>{permissionRememberLabel(permission)}</Check><Caption>Saved permissions can be revoked from Approvals.</Caption></div> : null}
      </Panel> : !failure && approval.kind === "scopeElevation" && (approval.subject?.computerPermission !== undefined || computerSessionAccess(approval.subject) === null) ? <Notice tone="warn" sentence="This permission request cannot be read." next="You can reject it and ask for a new request." /> : !failure && approval.kind === "scopeElevation" ? <Panel label="Computer access"><Facts>
        <Fact label="Access" value={computerSessionAccess(approval.subject)} />
        <Fact label="Machines" value={String(approval.subject?.target || "Your enrolled computers matching the request")} />
        <Fact label="Expires" value={formatMoment(approval.expiresAt)} />
      </Facts></Panel> : null}

      {promotion === null ? null : (
        <PromotionPanel
          approval={approval}
          subject={promotion}
          procedure={promoted}
          onOpenProcedure={onOpenProcedure}
        />
      )}

      {shutDoors === null ? null : (
        <Panel label="Which doors were shut">
          <Caption>
            The router tries these in order: your own hardware, then a subscription you already pay
            for, then anybody's money. It stopped because every one it tried was shut.
          </Caption>
          <ul className="os-nexus-doors">
            {shutDoors.map((door, i) => (
              <li className="os-nexus-door" key={`${door.name}:${i}`}>
                <div className="os-nexus-door-head">
                  <span className="os-mono">{door.name === "" ? "(unnamed)" : door.name}</span>
                  {door.door === "" ? null : <Chip tone="muted">{door.door}</Chip>}
                </div>
                <p className="os-caption">{door.reason}</p>
                {/* THE MACHINE-LEVEL DETAIL IS THE HALF SOMEBODY CAN ACT ON.
                    "Your fleet is unavailable" sends a person nowhere;
                    "laptop: offline" names the laptop to open. */}
                {door.considered.length === 0 ? null : (
                  <ul className="os-nexus-door-considered">
                    {door.considered.map((one) => (
                      <li key={one.subject}>
                        <span className="os-mono">{one.subject}</span>
                        <span className="os-caption">{one.reason}</span>
                      </li>
                    ))}
                  </ul>
                )}
              </li>
            ))}
          </ul>
          {shutDoors.length === 0 ? (
            <Caption>
              No door list was recorded with this one -- the refusal reached the run as text
              rather than as a report. The evidence below still says which condition it was.
            </Caption>
          ) : null}
        </Panel>
      )}

      <ApprovalEvidence collapsed={repositoryReview}>
      {/* THE EVIDENCE, VERBATIM AND IN THE DATA VOICE. This is the classifier's
          own account of why the run stopped rather than carrying on, and the
          rule id is where somebody goes to change the policy. A paraphrase
          would be this window's opinion about a decision the engine made.
          SAID ONCE on a promotion: "What you are promoting" carries its
          evidence -- the matches and the bindings the ladder counted -- and
          the generic panel would repeat the same reason in the data voice. */}
      {approval.kind === PROCEDURE_PROMOTION || isFeedback || !(approval.evidenceReason || approval.evidenceTier || approval.evidenceRuleId || approval.evidenceSource) ? null : (
        <Panel label="Why you were asked">
          <Subhead>The classifier's evidence</Subhead>
          <Facts>
            <Fact label="Tier" value={approval.evidenceTier} mono />
            <Fact label="Reason" value={approval.evidenceReason} />
            <Fact label="Rule" value={approval.evidenceRuleId} mono />
            <Fact label="Source" value={approval.evidenceSource} mono />
          </Facts>

        </Panel>
      )}

      <Panel label="What it is attached to">
        <Facts>
          {/* A RUN AND A STEP ONLY WHERE THERE ARE ONES. A routing review is
              raised by a sweep and names neither; a promotion names the
              FINISHED shadow run whose comparison met the threshold, and no
              step of it. An em dash beside "Step" on those says nothing. */}
          {approval.runId === "" ? null : (
            <Fact
              label={approval.kind === PROCEDURE_PROMOTION ? "Last comparison" : "Run"}
              value={
                run === null ? (
                  approval.runId
                ) : (
                  <button type="button" className="os-nexus-link" onClick={() => onOpenRun(run.id)}>
                    {runTitle(run)}
                  </button>
                )
              }
            />
          )}
          {approval.stepKey === "" ? null : <Fact label="Step" value={approval.stepKey} mono />}
          <Fact
            label="Raised"
            value={
              approval.requestedAt === "" ? "" : formatMoment(approval.requestedAt)
            }
            title={approval.requestedAt}
          />
          {/* TWO FACTS THAT ONLY EXIST ONCE THEY DO. An em dash beside
              "Decided by" on the queue's whole point -- an undecided approval
              -- is a line a reader takes in to learn nothing. */}
          {approval.expiresAt === "" || approval.kind === "scopeElevation" ? null : (
            <Fact
              label="Lapses"
              value={formatMoment(approval.expiresAt)}
              title={approval.expiresAt}
            />
          )}
          {approval.decidedBy === "" ? null : (
            <Fact label="Decided by" value={approval.decidedBy} mono />
          )}
        </Facts>

        {/* THE HASH IS SHOWN BECAUSE IT IS THE PROMISE. Deciding this approves
            THIS artifact and no other: if it changes before the run resumes,
            the decision is refused rather than carried across. Somebody
            comparing two approvals of the same command needs the value. A
            promotion carries it in its own panel, beside the version it pins,
            so it is said there once. */}
        {promotion !== null || isFeedback || failure || approval.kind === "scopeElevation" || approval.kind === "budget" ? null : (
          <>
            <Subhead>The exact thing you are deciding</Subhead>
            <CopyValue value={approval.artifactHash} label="artifact hash" />
            <Caption>
              {approvalParksARun(approval.kind)
                ? "Your decision is about this artifact only. If it changes before the run resumes, the decision is refused rather than carried over to the new one."
                : "Your decision is about this artifact only. If it changes before the decision is applied, the decision is refused rather than carried over to the new one."}
            </Caption>
          </>
        )}

        {subjectEntries.length === 0 ? null : (
          <>
            <Subhead>What it says</Subhead>
            <Facts>
              {subjectEntries.map(([key, value]) => (
                <Fact
                  key={key}
                  label={key}
                  value={
                    typeof value === "string" || typeof value === "number"
                      ? String(value)
                      : JSON.stringify(value)
                  }
                  mono
                />
              ))}
            </Facts>
          </>
        )}
      </Panel>
      </ApprovalEvidence>

      {approval.decision === "" ? null : (
        <Notice
          tone="info"
          sentence={`${approvalDecisionWord(approval)}${
            approval.decidedAt === "" ? "" : ` on ${formatMoment(approval.decidedAt)}`
          }.`}
          next={approvalDecisionNext(approval)}
        >
          {declineReply.trim() ? <p style={{ whiteSpace: "pre-wrap", overflowWrap: "anywhere", maxWidth: "80ch" }}>{declineReply}</p> : null}
        </Notice>
      )}
    </>
  );
}

/**
 * What an approval is attached to, in the row's quiet line.
 *
 * "a run" was the fallback when the run was not in the feed, and it is wrong
 * for the two kinds that park none: a routing review comes from the nightly
 * fold, and a promotion is about a PROCEDURE -- the finished shadow run it
 * names is where the last comparison happened, not what is being decided.
 */
function approvalContext(approval: ApprovalRow, run: RunRow | null): string {
  if (approval.kind === "routingReview") return "the nightly routing review";
  // SAID ONCE: a promotion's question names the goal the procedure serves, so
  // the row does not name it a second time beside it.
  if (approval.kind === PROCEDURE_PROMOTION) return "";
  return run === null ? "a run" : runTitle(run);
}

/**
 * The two acts' names.
 *
 * A PROMOTION NAMES ITS OWN OUTCOMES. The ladder writes the two options it
 * offers -- "Promote to canary", "Keep it in shadow" -- and an act that says
 * exactly what happens beats "Approve" beside a question about a rung. They
 * are the approval's own words, not ones invented here; a row without them
 * falls back to the words every other kind uses.
 */
function decisionLabels(approval: ApprovalRow): { approve: string; reject: string } {
  if (isRepositoryReview(approval)) return { approve: "Approve", reject: "Decline" };
  if (approval.kind === "scopeElevation") return { approve: executionDestinationChange(approval.subject)?.to === "workbench" ? "Use Workbench" : "Allow for this work", reject: "Reject" };
  if (approval.subject?.reviewType === "library-document") return { approve: "Apply all changes", reject: "Decline all" };
  // A promotion and a routing review say what their two options DO -- move to
  // canary, add the rule, remove the exclusion -- so the buttons carry the
  // options' own words rather than a generic Approve.
  if (approval.kind !== PROCEDURE_PROMOTION && approval.kind !== ROUTING_REVIEW) return { approve: "Approve", reject: "Reject" };
  const offered = (value: string) => approval.options.find((o) => o.value === value)?.label.trim() ?? "";
  const approve = offered("approved");
  const reject = offered("rejected");
  return { approve: approve || "Approve", reject: reject || "Reject" };
}

function approvalDecisionWord(approval: ApprovalRow): string {
  return isRepositoryReview(approval) && approval.decision === "rejected" ? "Declined" : decisionWord(approval.decision);
}

function approvalDecisionNext(approval: ApprovalRow): string {
  if (isRepositoryReview(approval)) {
    if (approval.decision === "rejected") return "This request will not proceed.";
    if (approval.decision === "approved") return "Work can continue within the approved scope. Production still requires a selected release.";
  }
  const direction = approval.subject?.direction;
  return approvalDecidedNext(approval.kind, approval.decision, typeof direction === "string" ? direction : "");
}

function repositoryReviewScope(approval: ApprovalRow): string {
  if (approval.subject?.operation === "propose_change") return "Approval allows a pull request within these paths. Merging and deployment need separate authorization.";
  if (approval.subject?.operation === "deliver_change") return "Approval allows independent review, required tests and merge queue admission within these paths. GitHub’s required reviews still apply. Select a production release separately.";
  return "The requested scope was not recorded.";
}

function ApprovalEvidence({ collapsed, children }: { collapsed: boolean; children: ReactNode }) {
  return collapsed ? <details className="nexus-technical"><summary>Technical details</summary>{children}</details> : <>{children}</>;
}

/**
 * What a promotion would move, and the evidence it rests on.
 *
 * BOTH HASHES ARE ON THE CARD (#5412). The construct version is the one the
 * ladder proposed; the artifact hash is the one the decision is checked
 * against. They are the same value when all is well -- the approval pins the
 * version -- and showing both is what lets a person see that for themselves.
 * When the catalog holds a NEWER version than the one proposed, the card says
 * so before the decision is refused for it.
 */
function PromotionPanel({
  approval,
  subject,
  procedure,
  onOpenProcedure,
}: {
  approval: ApprovalRow;
  subject: PromotionSubject;
  procedure: ProcedureRow | null;
  onOpenProcedure?: (constructId: string) => void;
}) {
  const title =
    procedure !== null
      ? procedureTitle(procedure)
      : subject.title.trim() || subject.constructName.trim() || "The learned procedure";
  const changed =
    procedure !== null &&
    procedure.procedureHash !== "" &&
    approval.artifactHash !== "" &&
    procedure.procedureHash !== approval.artifactHash;
  const from = [
    appWord(subject.recordedFrom.app),
    subject.recordedFrom.model,
    subject.recordedFrom.effort === "" ? "" : `${subject.recordedFrom.effort} effort`,
  ].filter((part) => part.trim() !== "");
  // WHERE IT WOULD RUN, and whether its matches were dry: two additive keys.
  // An engine that sends neither gets exactly the card it had -- an absent key
  // is not drawn as a dash, because "not said" is not a fact about the run.
  const where = promotionTargetWords(subject.target);
  return (
    <Panel label="What you are promoting">
      <Subhead>What you are promoting</Subhead>
      {changed ? (
        <Notice
          tone="warn"
          sentence="This procedure has changed since it was proposed."
          next="Deciding will be refused: the version below is not the one in your catalog now, and a changed procedure earns its own proposal."
        />
      ) : null}
      <Facts>
        <Fact
          label="Procedure"
          value={
            onOpenProcedure !== undefined && subject.constructId !== "" ? (
              <button
                type="button"
                className="os-nexus-link"
                onClick={() => onOpenProcedure(subject.constructId)}
              >
                {title}
              </button>
            ) : (
              title
            )
          }
        />
        <Fact label="Construct version" value={<CopyValue value={subject.procedureHash} label="construct version" />} />
        <Fact label="Artifact hash" value={<CopyValue value={approval.artifactHash} label="artifact hash" />} />
        <Fact
          label="Matches beside the app"
          value={subject.shadowMatches === null ? "" : `${subject.shadowMatches} in a row`}
        />
        <Fact
          label="Distinct bindings"
          value={
            subject.distinctBindings.length === 0 ? (
              "no parameter to vary"
            ) : (
              <BindingCounts counts={subject.distinctBindings} inputMap={procedure?.inputMap ?? {}} />
            )
          }
        />
        <Fact
          label="Recorded from"
          value={
            // Each part whole: a model id broken at its own hyphen reads as two.
            from.length === 0 ? (
              ""
            ) : (
              <>
                {from.map((part, i) => (
                  <span key={part}>
                    {i === 0 ? null : ", "}
                    <span className="os-nexus-procedure-nowrap">{part}</span>
                  </span>
                ))}
              </>
            )
          }
        />
        {where === "" ? null : <Fact label="Where it would run" value={where} />}
      </Facts>
      {/* DRY MATCHES ARE SAID ONCE, IN PLAIN WORDS. The count above is real,
          but what it counted was a comparison: promoting is the first time
          this procedure would act by itself. */}
      {subject.dryEvidence ? (
        <Caption>
          Its matches compared the commands it would run with the app&apos;s own; it has not run by itself yet.
        </Caption>
      ) : null}
    </Panel>
  );
}

/** One door the router tried, as the approval's subject records it. */
interface ShutDoor {
  door: string;
  name: string;
  reason: string;
  considered: Array<{ subject: string; reason: string }>;
}

/**
 * The door report off an `inferenceUnavailable` approval, or null for every
 * other kind.
 *
 * It returns an EMPTY ARRAY rather than null for an inference approval whose
 * subject carries no doors -- the refusal reached the run as text rather than
 * as a report, which happens on a resumed run -- so the panel still appears
 * and says so. Collapsing that into "not an inference approval" would hide the
 * one kind of park a person most needs to recognise.
 */
function doorsFromSubject(approval: ApprovalRow): ShutDoor[] | null {
  if (approval.kind !== "inferenceUnavailable") return null;
  const raw = approval.subject?.["doors"];
  if (!Array.isArray(raw)) return [];
  const out: ShutDoor[] = [];
  for (const entry of raw) {
    if (entry === null || typeof entry !== "object") continue;
    const record = entry as Record<string, unknown>;
    const considered: Array<{ subject: string; reason: string }> = [];
    const rawConsidered = record["considered"];
    if (Array.isArray(rawConsidered)) {
      for (const one of rawConsidered) {
        if (one === null || typeof one !== "object") continue;
        const c = one as Record<string, unknown>;
        considered.push({
          subject: typeof c["subject"] === "string" ? c["subject"] : "",
          reason: typeof c["reason"] === "string" ? c["reason"] : "",
        });
      }
    }
    out.push({
      door: typeof record["door"] === "string" ? record["door"] : "",
      name: typeof record["name"] === "string" ? record["name"] : "",
      reason: typeof record["reason"] === "string" ? record["reason"] : "",
      considered,
    });
  }
  return out;
}
