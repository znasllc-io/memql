import { useState } from "react";
import { GoalPlanReview, isGoalExecutionApproval } from "../apps/nexus/GoalPlanReview";
import { approvalFromRow, idTail, sameRow, type ApprovalRow } from "../apps/nexus/rows";
import { useRunApprovals } from "../apps/nexus/useNexusDirectory";
import { useSessionIfPresent } from "../chrome/access";
import { Button } from "../kit";
import type { AskTurn } from "./conversationSession";

export function AskGoalPlanReviews({ turns, discussionRunId }: { turns: AskTurn[]; discussionRunId?: string }) {
  const session = useSessionIfPresent();
  const runIds = [...new Set([discussionRunId, ...turns.flatMap(turn => [turn.runId, ...(turn.routed?.targets ?? []).map(target => target.runId)])]
    .filter((id): id is string => !!id).flatMap(id => [idTail(id), "v1:work:run:" + idTail(id)]))];
  return session?.access?.userId && runIds.length ? <RunPlans runIds={runIds} /> : null;
}

function RunPlans({ runIds }: { runIds: string[] }) {
  const { snapshot } = useRunApprovals(runIds);
  const [open, setOpen] = useState<ApprovalRow | null>(null);
  const plans = snapshot.rows.map(approvalFromRow).filter(row => !row.decision && isGoalExecutionApproval(row));
  // Keep a review visible while the decision reply races the live removal.
  const reviewing = open && runIds.some(id => sameRow(id, open.runId)) ? open : null;
  const visible = reviewing && !plans.some(row => sameRow(row.runId, reviewing.runId)) ? [...plans, reviewing] : plans;
  return <>{visible.map(row => {
    const key = row.id + "/" + row.artifactHash;
    return <section key={key} className="os-ask-goal-plan" aria-label="Goal plan review">
      <strong>{row.question || "Your goal needs approval"}</strong>
      {reviewing && row.id === reviewing.id && row.artifactHash === reviewing.artifactHash ? <>
        <GoalPlanReview approval={row} disabled={snapshot.state !== "live" || !!snapshot.error || !plans.includes(row)} />
        <Button tone="quiet" onClick={() => setOpen(null)}>Close review</Button></> :
        <Button onClick={() => setOpen(row)}>Review plan</Button>}
    </section>;
  })}</>;
}
