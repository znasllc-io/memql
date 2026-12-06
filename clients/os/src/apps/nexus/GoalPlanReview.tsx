import { useCallback, useEffect, useRef, useState } from "react";
import { isRoleTestWindow } from "@znasllc-io/memql-sdk-core/identityadmin";
import { useAuthSource } from "../../auth/context";
import { assertionPrompt, type PasskeyPrompt } from "../../auth/passkeys";
import { useSession } from "../../chrome/access";
import { Button, Caption, Check, Notice, Panel } from "../../kit";
import { useOsConnection } from "../../live/connection";
import { sameRow, type ApprovalRow } from "./rows";

interface Effect {
  operation: string;
  target: string;
  description: string;
  destructive: boolean;
  computerPermission?: Record<string, unknown>;
}
interface Plan {
  version: 1;
  reviewType: "goal-execution";
  statement: string;
  automation: string;
  ownerUserId: string;
  runId: string;
  firstUseAcknowledgementRequired: boolean;
  firstUseDisclosure?: string;
  steps: { title: string; effects: Effect[] | null }[];
}

export function isGoalExecutionApproval(row: ApprovalRow): boolean {
  return row.kind === "planReview" && row.subject?.reviewType === "goal-execution";
}

function object(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function isPlan(value: unknown): value is Plan {
  return object(value) && value.version === 1 && value.reviewType === "goal-execution" &&
    typeof value.statement === "string" && typeof value.automation === "string" &&
    typeof value.ownerUserId === "string" && typeof value.runId === "string" &&
    (value.firstUseDisclosure === undefined || typeof value.firstUseDisclosure === "string") && typeof value.firstUseAcknowledgementRequired === "boolean" && Array.isArray(value.steps) && value.steps.length > 0 &&
    value.steps.every(step => object(step) && typeof step.title === "string" && (step.effects === null ||
      (Array.isArray(step.effects) && step.effects.every(effect => object(effect) &&
        typeof effect.operation === "string" && typeof effect.target === "string" &&
        typeof effect.description === "string" && typeof effect.destructive === "boolean" &&
        (effect.computerPermission === undefined || object(effect.computerPermission))))));
}

function problem(error: unknown): string {
  if (error instanceof DOMException && error.name === "NotAllowedError") return "Passkey approval was cancelled. You can try again.";
  return error instanceof Error ? error.message : "Could not complete this review. Try again.";
}

// Replacing an artifact, actor or run discards its draft, in-flight assertion and unsent proof.
export function GoalPlanReview({ approval, disabled = false }: { approval: ApprovalRow; disabled?: boolean }) {
  const session = useSession();
  const owner = session.access?.userId ?? "";
  if (!owner || !session.config.authEnabled || isRoleTestWindow()) return <Notice tone="info" sentence="Open your signed-in MemQL session to review this plan." />;
  return <Review key={JSON.stringify([owner, approval.id, approval.runId, approval.artifactHash])} owner={owner} approval={approval} disabled={disabled} />;
}

function Review({ owner, approval, disabled }: { owner: string; approval: ApprovalRow; disabled: boolean }) {
  const { config } = useSession();
  const auth = useAuthSource();
  const connection = useOsConnection();
  const [plan, setPlan] = useState<Plan>();
  const [needsAcknowledgement, setNeedsAcknowledgement] = useState(false);
  const [acknowledged, setAcknowledged] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [retryDecision, setRetryDecision] = useState(false);
  const controller = useRef<AbortController | null>(null);
  const prompt = useRef<PasskeyPrompt | null>(null);
  const inFlight = useRef(false);
  const proof = useRef<{value: string; acknowledged: boolean; at: number} | null>(null);
  const { id: approvalId, artifactHash, runId } = approval;
  const blocked = disabled && !retryDecision;

  const post = useCallback(async (endpoint: string, body: object, signal: AbortSignal) => {
    const token = await auth.bearer();
    if (!token) throw new Error("Sign in again to review this plan.");
    const response = await fetch("/auth/webauthn/goal-plan/" + endpoint, {
      method: "POST", credentials: "same-origin", cache: "no-store", redirect: "error",
      headers: { Authorization: "Bearer " + token, "Content-Type": "application/json" },
      body: JSON.stringify(body), signal: AbortSignal.any([signal, AbortSignal.timeout(20000)]),
    });
    const data: unknown = await response.json();
    if (!response.ok || !object(data)) throw new Error(object(data) && typeof data.message === "string" ? data.message : "The current plan could not be verified.");
    return data;
  }, [auth]);

  const reviewedPlan = useCallback((data: Record<string, unknown>) => {
    if (typeof data.approvalId !== "string" || !sameRow(data.approvalId, approvalId) ||
      data.artifactHash !== artifactHash || typeof data.needsAcknowledgement !== "boolean" || !isPlan(data.plan) || !sameRow(data.plan.runId, runId) ||
      !sameRow(data.plan.ownerUserId, owner)) throw new Error("This review changed. Open its current plan.");
    if (data.needsAcknowledgement && !data.plan.firstUseDisclosure?.trim()) {
      throw new Error("The first-use access disclosure is missing. Reload the plan before approving.");
    }
    return data.plan;
  }, [owner, approvalId, artifactHash, runId]);

  useEffect(() => {
    const lifecycle = new AbortController();
    controller.current = lifecycle;
    setError("");
    void post("review", { approvalId, artifactHash }, lifecycle.signal).then(data => {
      if (!lifecycle.signal.aborted) { setPlan(reviewedPlan(data)); setNeedsAcknowledgement(data.needsAcknowledgement === true); }
    }).catch(err => { if (!lifecycle.signal.aborted) setError(problem(err)); });
    return () => { lifecycle.abort(); prompt.current?.close(); proof.current = null; };
  }, [post, approvalId, artifactHash, reviewedPlan, attempt]);

  async function decide(decision: "approved" | "rejected") {
    const signal = controller.current?.signal;
    if (!signal || signal.aborted || !connection || !plan || blocked || inFlight.current || result ||
        (decision === "approved" && needsAcknowledgement && !acknowledged)) return;
    inFlight.current = true;
    setBusy(true); setError("");
    try {
      let answer: {proof: string; acknowledged: boolean} | undefined;
      if (decision === "approved") {
        if (!proof.current) {
          prompt.current = assertionPrompt(config);
          const begin = await post("begin", { approvalId, artifactHash, acknowledged }, signal);
          reviewedPlan(begin);
          if (typeof begin.challengeId !== "string" || !begin.challengeId || begin.acknowledged !== acknowledged ||
              !object(begin.requestOptions) || !object(begin.requestOptions.publicKey)) throw new Error("The passkey challenge did not match this plan.");
          signal.throwIfAborted();
          const credential = await prompt.current.get(begin.requestOptions.publicKey);
          const finish = await post("finish", { challengeId: begin.challengeId, credential }, signal);
          if (typeof finish.proof !== "string" || !finish.proof) throw new Error("The passkey check did not return an approval.");
          signal.throwIfAborted();
          proof.current = {value: finish.proof, acknowledged, at: Date.now()};
        }
        answer = {proof: proof.current.value, acknowledged: proof.current.acknowledged};
      }
      signal.throwIfAborted();
      const reply = await connection.query.decideApproval({ approvalId, decision, ...(answer && {answer}) }, {signal});
      const receipt = reply.rows()[0];
      if (!receipt || typeof receipt.approvalId !== "string" || !sameRow(receipt.approvalId, approvalId) ||
          typeof receipt.runId !== "string" || !sameRow(receipt.runId, runId) || receipt.decision !== decision ||
          (decision === "approved" && typeof receipt.runResumed !== "boolean")) throw new Error("The cluster could not confirm your decision. Try again.");
      if (!signal.aborted) {
        if (decision === "approved" && !receipt.runResumed) {
          setRetryDecision(true);
          setError("Plan approved. Work is still paused. Retry to resume this run.");
        } else {
          proof.current = null;
          setResult(decision === "approved" ? "Plan approved. Work is resuming." : "Plan declined. The proposed operations will not run.");
        }
      }
    } catch (err) {
      if (!signal.aborted) {
        // First retry the exact decision: it may already have committed.
        // A rejected, expired receipt then needs a fresh passkey assertion.
        if (proof.current && Date.now() - proof.current.at >= 300000) proof.current = null;
        setRetryDecision(!!proof.current);
        setError(problem(err));
      }
    } finally {
      prompt.current?.close(); prompt.current = null; inFlight.current = false;
      if (!signal.aborted) setBusy(false);
    }
  }

  return <Panel label="Goal execution plan"><div className="os-goal-plan">
    {!plan && !error && <p role="status">Loading the plan for your review…</p>}
    {plan && <>
      <h3>{plan.statement || plan.automation}</h3>
      {!result && <p>Work is paused for this decision. Approving lets MemQL carry out the operations below. A new operation or changed target requires another review.</p>}
      <ol>{plan.steps.map((step, index) => <li key={index}><strong>{step.title}</strong>
        {step.effects?.length ? <ul>{step.effects.map((effect, n) => <li key={n}>
          {effect.destructive && <strong className="os-goal-plan-destructive">Destructive change · </strong>}
          <span>{effect.operation} · {effect.target}</span><p>{effect.description}</p>
          {effect.computerPermission && <MachineScope scope={effect.computerPermission} />}
        </li>)}</ul> : <p>Any new operation discovered during this step will require review.</p>}
      </li>)}</ol>
      {result ? <p role="status">{result}</p> : <>
        {needsAcknowledgement && plan.firstUseDisclosure && <p>{plan.firstUseDisclosure}</p>}
        {needsAcknowledgement && <Check checked={acknowledged} disabled={busy || disabled || retryDecision} onChange={setAcknowledged}>I understand that approving with my passkey lets MemQL carry out every operation listed in this plan.</Check>}
        <div className="os-goal-plan-actions">{!retryDecision && <Button disabled={disabled || busy || !connection} onClick={() => void decide("rejected")}>Decline plan</Button>}
        <Button tone="primary" disabled={blocked || busy || !connection || (needsAcknowledgement && !acknowledged)} onClick={() => void decide("approved")}>{retryDecision ? "Retry approval" : "Approve with passkey"}</Button></div>
        {busy && <Caption>Waiting for confirmation…</Caption>}
      </>}
    </>}
    {error && <Notice tone="error" sentence={error} />}
    {!plan && error && <Button onClick={() => setAttempt(n => n + 1)}>Reload plan</Button>}
  </div></Panel>;
}

function MachineScope({ scope }: { scope: Record<string, unknown> }) {
  const fields = [["Computer", scope.machineLabel], ["Machine ID", scope.machineId], ["Path", scope.directory],
    ["Command", scope.command], ["Working directory", scope.cwd], ["Time limit", typeof scope.timeoutSeconds === "number" ? scope.timeoutSeconds + " seconds" : ""]];
  return <dl>{fields.map(([label, value]) => typeof value === "string" && value ? <div key={String(label)}><dt>{String(label)}</dt><dd><code>{value}</code></dd></div> : null)}</dl>;
}
