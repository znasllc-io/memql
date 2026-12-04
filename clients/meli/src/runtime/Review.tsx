import { ErrorNotice } from "../ErrorDetails";
import { InputHint, MeliFailure, problem, type MeliMessage } from "../problems";
import { useCallback, useEffect, useRef, useState } from "react";
import { useRuntime } from "./Runtime";
import {
  PlanPasskeyButton,
  type PreparedAssertion,
  type PlanAssertion,
} from "./passkey";
import { sameRow, type Approval } from "./client";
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

export function isGoalExecutionApproval(row: Approval): boolean {
  return (
    row.kind === "planReview" && row.subject?.reviewType === "goal-execution"
  );
}

function object(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function isPlan(value: unknown): value is Plan {
  return (
    object(value) &&
    value.version === 1 &&
    value.reviewType === "goal-execution" &&
    typeof value.statement === "string" &&
    typeof value.automation === "string" &&
    typeof value.ownerUserId === "string" &&
    typeof value.runId === "string" &&
    (value.firstUseDisclosure === undefined ||
      typeof value.firstUseDisclosure === "string") &&
    typeof value.firstUseAcknowledgementRequired === "boolean" &&
    Array.isArray(value.steps) &&
    value.steps.length > 0 &&
    value.steps.every(
      (step) =>
        object(step) &&
        typeof step.title === "string" &&
        (step.effects === null ||
          (Array.isArray(step.effects) &&
            step.effects.every(
              (effect) =>
                object(effect) &&
                typeof effect.operation === "string" &&
                typeof effect.target === "string" &&
                typeof effect.description === "string" &&
                typeof effect.destructive === "boolean" &&
                (effect.computerPermission === undefined ||
                  object(effect.computerPermission)),
            ))),
    )
  );
}

function agentOperation(effect: Effect | undefined) {
  return (
    !!effect &&
    !effect.destructive &&
    !effect.computerPermission &&
    (effect.operation === "agents.runAgentTurn" ||
      (effect.operation === "builtin" &&
        effect.target === "agents.runAgentTurn"))
  );
}

function reviewProblem(error: unknown): MeliMessage {
  if (error instanceof DOMException && error.name === "NotAllowedError")
    return "Passkey approval was cancelled. You can try again.";
  return problem(error, "Meli couldn’t complete this review. Try again.");
}

// Replacing an artifact, actor or run discards its draft, in-flight assertion and unsent proof.
export function GoalPlanReview({
  approval,
  disabled = false,
}: {
  approval: Approval;
  disabled?: boolean;
}) {
  const { access } = useRuntime();
  const owner = access.userId;
  return (
    <Review
      key={JSON.stringify([
        owner,
        approval.id,
        approval.runId,
        approval.artifactHash,
      ])}
      owner={owner}
      approval={approval}
      disabled={disabled}
    />
  );
}

function Review({
  owner,
  approval,
  disabled,
}: {
  owner: string;
  approval: Approval;
  disabled: boolean;
}) {
  const { config, identity: auth, client: connection } = useRuntime();
  const [plan, setPlan] = useState<Plan>();
  const [needsAcknowledgement, setNeedsAcknowledgement] = useState(false);
  const [acknowledged, setAcknowledged] = useState(false);
  const [error, setError] = useState<MeliMessage>("");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [retryDecision, setRetryDecision] = useState(false);
  const controller = useRef<AbortController | null>(null);
  const [prompting, setPrompting] = useState(false);
  const inFlight = useRef(false);
  const proof = useRef<{
    value: string;
    acknowledged: boolean;
    at: number;
  } | null>(null);
  const { id: approvalId, artifactHash, runId } = approval;
  const blocked = disabled && !retryDecision;

  const post = useCallback(
    async (endpoint: string, body: object, signal: AbortSignal) => {
      const token = await auth.bearer();
      if (!token) throw new InputHint("Sign in again to review this plan.");
      const response = await fetch("/auth/webauthn/goal-plan/" + endpoint, {
        method: "POST",
        credentials: "same-origin",
        cache: "no-store",
        redirect: "error",
        headers: {
          Authorization: "Bearer " + token,
          "Content-Type": "application/json",
        },
        body: JSON.stringify(body),
        signal: AbortSignal.any([signal, AbortSignal.timeout(20000)]),
      });
      const data: unknown = await response.json();
      if (!response.ok || !object(data))
        throw new MeliFailure("Meli couldn’t verify the current plan.", data);
      return data;
    },
    [auth],
  );

  const reviewedPlan = useCallback(
    (data: Record<string, unknown>) => {
      if (
        typeof data.approvalId !== "string" ||
        !sameRow(data.approvalId, approvalId) ||
        data.artifactHash !== artifactHash ||
        typeof data.needsAcknowledgement !== "boolean" ||
        !isPlan(data.plan) ||
        !sameRow(data.plan.runId, runId) ||
        !sameRow(data.plan.ownerUserId, owner)
      )
        throw new InputHint("This review changed. Open its current plan.");
      if (data.needsAcknowledgement && !data.plan.firstUseDisclosure?.trim()) {
        throw new InputHint(
          "The first-use access disclosure is missing. Reload the plan before approving.",
        );
      }
      return data.plan;
    },
    [owner, approvalId, artifactHash, runId],
  );

  useEffect(() => {
    const lifecycle = new AbortController();
    controller.current = lifecycle;
    setError("");
    void post("review", { approvalId, artifactHash }, lifecycle.signal)
      .then((data) => {
        if (!lifecycle.signal.aborted) {
          setPlan(reviewedPlan(data));
          setNeedsAcknowledgement(data.needsAcknowledgement === true);
        }
      })
      .catch((err) => {
        if (!lifecycle.signal.aborted) setError(reviewProblem(err));
      });
    return () => {
      lifecycle.abort();
      proof.current = null;
    };
  }, [post, approvalId, artifactHash, reviewedPlan, attempt]);

  const prepareAssertion = useCallback(
    async (signal: AbortSignal): Promise<PreparedAssertion> => {
      const begin = await post(
        "begin",
        { approvalId, artifactHash, acknowledged },
        signal,
      );
      reviewedPlan(begin);
      const expiresAt =
        typeof begin.expiresAt === "string" ? Date.parse(begin.expiresAt) : NaN;
      if (
        typeof begin.challengeId !== "string" ||
        !begin.challengeId ||
        begin.acknowledged !== acknowledged ||
        !object(begin.requestOptions) ||
        !object(begin.requestOptions.publicKey) ||
        !Number.isFinite(expiresAt)
      ) {
        throw new InputHint("The passkey challenge did not match this plan.");
      }
      return {
        id: begin.challengeId,
        publicKey: begin.requestOptions.publicKey,
        expiresAt,
      };
    },
    [post, approvalId, artifactHash, acknowledged, reviewedPlan],
  );

  async function decide(
    decision: "approved" | "rejected",
    assertion?: PlanAssertion,
  ) {
    const signal = controller.current?.signal;
    if (
      !signal ||
      signal.aborted ||
      !connection ||
      !plan ||
      blocked ||
      inFlight.current ||
      result ||
      (decision === "approved" && needsAcknowledgement && !acknowledged)
    )
      return;
    inFlight.current = true;
    setBusy(true);
    setError("");
    try {
      let answer: { proof: string; acknowledged: boolean } | undefined;
      if (decision === "approved") {
        if (!proof.current) {
          if (!assertion) return;
          const finish = await post("finish", assertion, signal);
          if (typeof finish.proof !== "string" || !finish.proof)
            throw new InputHint(
              "The passkey check did not return an approval.",
            );
          signal.throwIfAborted();
          proof.current = { value: finish.proof, acknowledged, at: Date.now() };
        }
        answer = {
          proof: proof.current.value,
          acknowledged: proof.current.acknowledged,
        };
      }
      signal.throwIfAborted();
      const reply = await connection.read(
        "decide",
        { approvalId, decision, ...(answer && { answer }) },
        { signal },
      );
      const receipt = reply.rows[0];
      if (
        !receipt ||
        typeof receipt.approvalId !== "string" ||
        !sameRow(receipt.approvalId, approvalId) ||
        typeof receipt.runId !== "string" ||
        !sameRow(receipt.runId, runId) ||
        receipt.decision !== decision ||
        (decision === "approved" && typeof receipt.runResumed !== "boolean")
      )
        throw new InputHint(
          "The cluster could not confirm your decision. Try again.",
        );
      if (!signal.aborted) {
        if (decision === "approved" && !receipt.runResumed) {
          setRetryDecision(true);
          setError(
            "Plan approved. Work is still paused. Retry to resume this run.",
          );
        } else {
          proof.current = null;
          setResult(
            decision === "approved"
              ? "Plan approved. Work is resuming."
              : "Plan declined. The proposed operations will not run.",
          );
        }
      }
    } catch (err) {
      if (!signal.aborted) {
        // First retry the exact decision: it may already have committed.
        // A rejected, expired receipt then needs a fresh passkey assertion.
        if (proof.current && Date.now() - proof.current.at >= 300000)
          proof.current = null;
        setRetryDecision(!!proof.current);
        setError(reviewProblem(err));
      }
    } finally {
      setPrompting(false);
      inFlight.current = false;
      if (!signal.aborted) setBusy(false);
    }
  }

  return (
    <section aria-label="Work execution plan">
      <div className="meli-plan">
        {!plan && !error && (
          <p role="status">Loading the plan for your review…</p>
        )}
        {plan && (
          <>
            <p>
              <strong>{plan.statement || plan.automation}</strong>
            </p>
            {!result && (
              <p>
                Work is paused for this decision. Approving lets MemQL carry out
                the operations below. A new operation or changed target requires
                another review.
              </p>
            )}
            <ol>
              {plan.steps.map((step, index) => (
                <li key={index}>
                  <strong>
                    {step.title === "reason" &&
                    step.effects?.length === 1 &&
                    agentOperation(step.effects[0])
                      ? "Have the agent work on this request"
                      : step.title}
                  </strong>
                  {step.effects?.length ? (
                    <ul>
                      {step.effects.map((effect, n) => (
                        <li key={n}>
                          {effect.destructive && (
                            <strong className="meli-plan-destructive">
                              Destructive change ·{" "}
                            </strong>
                          )}
                          {agentOperation(effect) ? (
                            <details>
                              <summary>Agent operation</summary>
                              <p>
                                {effect.operation} · {effect.target}
                              </p>
                              <p>{effect.description}</p>
                            </details>
                          ) : (
                            <>
                              <span>
                                {effect.operation} · {effect.target}
                              </span>
                              <p>{effect.description}</p>
                            </>
                          )}
                          {effect.computerPermission && (
                            <MachineScope scope={effect.computerPermission} />
                          )}
                        </li>
                      ))}
                    </ul>
                  ) : (
                    <p>
                      Any new operation discovered during this step will require
                      review.
                    </p>
                  )}
                </li>
              ))}
            </ol>
            {result ? (
              <p role="status">{result}</p>
            ) : (
              <>
                {needsAcknowledgement && plan.firstUseDisclosure && (
                  <p>{plan.firstUseDisclosure}</p>
                )}
                {needsAcknowledgement && (
                  <label>
                    <input
                      type="checkbox"
                      checked={acknowledged}
                      disabled={busy || prompting || disabled || retryDecision}
                      onChange={(e) => setAcknowledged(e.target.checked)}
                    />
                    I understand that approving with my passkey lets MemQL carry
                    out every operation listed in this plan.
                  </label>
                )}
                <div className="meli-plan-actions">
                  {!retryDecision && (
                    <button
                      disabled={disabled || busy || prompting || !connection}
                      onClick={() => void decide("rejected")}
                    >
                      Decline plan
                    </button>
                  )}
                  {retryDecision ? (
                    <button
                      disabled={blocked || busy || !connection}
                      onClick={() => void decide("approved")}
                    >
                      Retry approval
                    </button>
                  ) : blocked ||
                    busy ||
                    !connection ||
                    (needsAcknowledgement && !acknowledged) ? (
                    <button type="button" disabled>
                      Approve with passkey
                    </button>
                  ) : (
                    <PlanPasskeyButton
                      origin={new URL(config.identityUrl).origin}
                      prepare={prepareAssertion}
                      onPrompting={setPrompting}
                      onAssertion={(assertion) =>
                        void decide("approved", assertion)
                      }
                    />
                  )}
                </div>
                {(busy || prompting) && (
                  <small role="status">
                    {prompting
                      ? "Confirm with your passkey…"
                      : "Saving your decision…"}
                  </small>
                )}
              </>
            )}
          </>
        )}
        {error && <ErrorNotice value={error} />}
        {!plan && error && (
          <button onClick={() => setAttempt((n) => n + 1)}>Reload plan</button>
        )}
      </div>
    </section>
  );
}

function MachineScope({ scope }: { scope: Record<string, unknown> }) {
  const fields = [
    ["Computer", scope.machineLabel],
    ["Machine ID", scope.machineId],
    ["Path", scope.directory],
    ["Command", scope.command],
    ["Working directory", scope.cwd],
    [
      "Time limit",
      typeof scope.timeoutSeconds === "number"
        ? scope.timeoutSeconds + " seconds"
        : "",
    ],
  ];
  return (
    <dl>
      {fields.map(([label, value]) =>
        typeof value === "string" && value ? (
          <div key={String(label)}>
            <dt>{String(label)}</dt>
            <dd>
              <code>{value}</code>
            </dd>
          </div>
        ) : null,
      )}
    </dl>
  );
}
