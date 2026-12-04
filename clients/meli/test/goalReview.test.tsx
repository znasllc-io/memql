import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { GoalPlanReview } from "../src/runtime/Review";
import { approvalFromRow } from "../src/runtime/client";

const fixture = vi.hoisted(() => ({
  runtime: {
    access: { userId: "owner" },
    config: { identityUrl: "https://identity.example.test" },
    identity: { bearer: vi.fn(async () => "test-bearer") },
    client: { read: vi.fn() },
  },
}));
vi.mock("../src/runtime/Runtime", () => ({
  useRuntime: () => fixture.runtime,
}));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

it("discloses destructive targets, requires first-use consent and submits the bound assertion proof to the existing approval", async () => {
  const digest = "c".repeat(64),
    record = approvalFromRow({
      id: "plan",
      kind: "planReview",
      subject: { reviewType: "goal-execution" },
      runId: "run",
      artifactHash: digest,
    });
  const plan = {
    version: 1,
    reviewType: "goal-execution",
    ownerUserId: "owner",
    runId: "run",
    automation: "cleanup",
    statement: "Review staging cleanup",
    firstUseAcknowledgementRequired: true,
    firstUseDisclosure:
      "The harness can operate on the resources your account can access.",
    steps: [
      {
        title: "Remove staging copy",
        effects: [
          {
            operation: "delete",
            target: "staging copy",
            description: "Remove the reviewed copy",
            destructive: true,
          },
        ],
      },
    ],
  };
  const env = {
    approvalId: "plan",
    artifactHash: digest,
    needsAcknowledgement: true,
    plan,
  };
  const calls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init: RequestInit) => {
      expect(init.headers).toMatchObject({
        Authorization: "Bearer test-bearer",
      });
      const body = JSON.parse(String(init.body));
      const action = url.split("/").at(-1)!;
      calls.push(action);
      if (action === "review") {
        expect(body).toEqual({ approvalId: "plan", artifactHash: digest });
        return Response.json(env);
      }
      if (action === "begin") {
        expect(body).toEqual({
          approvalId: "plan",
          artifactHash: digest,
          acknowledged: true,
        });
        return Response.json({
          ...env,
          acknowledged: true,
          expiresAt: new Date(Date.now() + 30000).toISOString(),
          challengeId: "ceremony",
          requestOptions: { publicKey: { challenge: "opaque" } },
        });
      }
      expect(body).toEqual({
        challengeId: "ceremony",
        credential: { id: "registered" },
      });
      return Response.json({ proof: "one-use-proof" });
    }),
  );
  fixture.runtime.client.read.mockResolvedValue({
    rows: [
      {
        approvalId: "plan",
        runId: "run",
        decision: "approved",
        runResumed: true,
      },
    ],
  });
  render(<GoalPlanReview approval={record} />);
  const approve = await screen.findByRole("button", {
    name: "Approve with passkey",
  });
  expect((approve as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByText("delete · staging copy")).toBeTruthy();
  fireEvent.click(approve);
  expect(calls).toEqual(["review"]);
  fireEvent.click(screen.getByRole("checkbox"));
  const frame = (await screen.findByLabelText(
    "Approve with passkey",
  )) as HTMLIFrameElement;
  const origin = fixture.runtime.config.identityUrl;
  const send = (source: MessageEventSource, sender: string) =>
    fireEvent(
      window,
      new MessageEvent("message", {
        origin: sender,
        source,
        data: {
          type: "meli:plan-passkey",
          phase: "credential",
          credential: { id: "registered" },
        },
      }),
    );
  const target = frame.contentWindow!;
  expect(frame.getAttribute("allow")).toBe(
    "publickey-credentials-get " + origin,
  );
  expect(frame.src).toBe(origin + "/passkey/goal-plan");
  const deliver = vi.spyOn(target, "postMessage");
  fireEvent.load(frame);
  expect(deliver).toHaveBeenCalledWith(
    { type: "meli:prepare-passkey", publicKey: { challenge: "opaque" } },
    origin,
  );
  send(window, origin);
  send(target, "https://wrong.example.test");
  expect(calls).toEqual(["review", "begin"]);
  send(target, origin);
  send(target, origin);
  expect(
    await screen.findByText("Plan approved. Work is resuming."),
  ).toBeTruthy();
  expect(calls).toEqual(["review", "begin", "finish"]);
  expect(fixture.runtime.client.read).toHaveBeenCalledWith(
    "decide",
    {
      approvalId: "plan",
      decision: "approved",
      answer: { proof: "one-use-proof", acknowledged: true },
    },
    expect.objectContaining({ signal: expect.anything() }),
  );
});
