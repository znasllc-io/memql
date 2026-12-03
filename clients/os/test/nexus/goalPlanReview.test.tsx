import type { ReactNode } from "react";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { AuthSourceProvider } from "../../src/auth/context";
import { GoalPlanReview } from "../../src/apps/nexus/GoalPlanReview";
import { approvalFromRow } from "../../src/apps/nexus/rows";
import { AskSurface } from "../../src/ask/AskSurface";
import { ConversationSession, type AskTurn } from "../../src/ask/conversationSession";
import { NexusApp } from "../../src/apps/nexus/NexusApp";
import { approvalRow, fakeConnection, runRow, withSession } from "./harness";

const h = vi.hoisted(() => ({connection: null as unknown, get: vi.fn(), close: vi.fn()}));
vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection, bridgePathFor: (base: string) => base + "_memql/ws", osBridgePath: "/_memql/ws",
}));
vi.mock("../../src/auth/passkeys", async original => ({
  ...(await original<typeof import("../../src/auth/passkeys")>()), assertionPrompt: () => ({get:h.get, close:h.close}),
}));
afterEach(() => {cleanup(); vi.unstubAllGlobals(); vi.clearAllMocks();});

const digest = "a".repeat(64);
const auth = {bearer: async () => "browser-user-token", refresh: async () => null};
const row = approvalRow({id:"plan",runId:"run",kind:"planReview",artifactHash:digest,question:"Review archive cleanup",
  subject:{reviewType:"goal-execution", statement:"Unverified graph text"}});
const plan = {version:1, reviewType:"goal-execution", ownerUserId:"me", runId:"run", automation:"archive", statement:"Clear yesterday’s archive",
  firstUseAcknowledgementRequired:true, firstUseDisclosure:"This harness can use the data, tools and computers your account can access.",
  steps:[{title:"Remove the reviewed copy",effects:[{operation:"delete",target:"/archives/yesterday",description:"Permanently remove this file.",destructive:true}]}]};
function setup(options: {alreadyAccepted?:boolean;beginDigest?:string;missingDisclosure?:boolean} = {}) {
  const connection = fakeConnection({approvals:[row],runs:[runRow({id:"run",status:"waiting"})]});
  h.connection=connection;
  h.get.mockResolvedValue({id:"credential"});
  const envelope = {approvalId:"plan",artifactHash:digest,needsAcknowledgement:!options.alreadyAccepted,plan: options.missingDisclosure ? {...plan,firstUseDisclosure:undefined} : plan};
  const post=vi.fn(async (path:string, init:RequestInit) => {
    expect(init.headers).toMatchObject({Authorization:"Bearer browser-user-token"});
    expect(init.credentials).toBe("same-origin");
    const body=JSON.parse(String(init.body));
    switch(path) {
      case "/auth/webauthn/goal-plan/review":
        expect(body).toEqual({approvalId:"plan",artifactHash:digest});
        return Response.json(envelope);
      case "/auth/webauthn/goal-plan/begin":
        expect(body).toEqual({approvalId:"plan",artifactHash:digest,acknowledged:!options.alreadyAccepted});
        return Response.json({...envelope,artifactHash:options.beginDigest??digest,acknowledged:body.acknowledged,challengeId:"challenge",requestOptions:{publicKey:{challenge:"signed-intent"}}});
      case "/auth/webauthn/goal-plan/finish":
        expect(body).toEqual({challengeId:"challenge",credential:{id:"credential"}});
        return Response.json({proof:"single-use-proof"});
      default: throw Error("Unexpected endpoint " + path);
    }
  });
  vi.stubGlobal("fetch",post);
  return {connection,post};
}
function mount(child:ReactNode) {return render(withSession(<AuthSourceProvider source={auth}>{child}</AuthSourceProvider>));}

it("opens the native plan in an Ask work conversation and requests the passkey only after first-use consent",async()=>{
  const {connection,post}=setup();
  const turn:AskTurn={id:"turn",runId:"run",goalId:"goal",background:true,state:"waiting",workStatus:"waiting",prompt:"Clean the archive",answer:"",activity:[],startedAt:"2026-10-05T10:00:00Z"};
  const transport={ask:vi.fn(()=>({cancel(){}})),conversations:{list:async()=>[],create:async()=>({id:"chat",title:"Chat"}),read:async()=>[turn]}};
  const session=new ConversationSession(transport);
  await session.select("chat");
  try {
    mount(<AskSurface access={{canOpenFleet:true}} transport={transport} conversation={session} variant="sheet" availability={{state:"ready",message:"",refresh(){}}} />);
    fireEvent.click(await screen.findByRole("button",{name:"Review plan"}));
    expect(await screen.findByRole("heading",{name:plan.statement})).toBeTruthy();
    expect(screen.queryByText("Unverified graph text")).toBeNull();
    expect(screen.getByText("Permanently remove this file.")).toBeTruthy();
    expect(screen.getByText(/Destructive change/)).toBeTruthy();
    expect(screen.getByText(plan.firstUseDisclosure)).toBeTruthy();
    const approve=screen.getByRole("button",{name:"Approve with passkey"}) as HTMLButtonElement;
    expect(approve.disabled).toBe(true);
    expect(post.mock.calls.map(([path])=>path)).toEqual(["/auth/webauthn/goal-plan/review"]);
    fireEvent.click(screen.getByRole("checkbox"));
    fireEvent.click(approve); fireEvent.click(approve);
    expect(await screen.findByText("Plan approved. Work is resuming.")).toBeTruthy();
    expect(h.get).toHaveBeenCalledTimes(1);
    expect(connection.query.decideApproval.mock.calls.map(([body])=>body)).toEqual([{approvalId:"plan",decision:"approved",answer:{proof:"single-use-proof",acknowledged:true}}]);
  } finally {session.dispose();}
});

it("declines the plan from Nexus without an assertion or generic approve button",async()=>{
  const {connection,post}=setup();
  mount(<NexusApp sectionId="approvals" navigate={()=>{}} askContext={()=>{}} />);
  const list=await screen.findByRole("list",{name:"Approvals waiting for you"}).catch(()=>screen.findByLabelText("Approvals waiting for you"));
  const item=list.querySelector("button"); expect(item).toBeTruthy(); fireEvent.click(item!);
  fireEvent.click(await screen.findByRole("button",{name:"Decline plan"}));
  expect(await screen.findByText("Plan declined. The proposed operations will not run.")).toBeTruthy();
  expect(connection.query.decideApproval.mock.calls.map(([body])=>body)).toEqual([{approvalId:"plan",decision:"rejected"}]);
  expect(post).toHaveBeenCalledTimes(1);
  expect(h.get).not.toHaveBeenCalled();
  expect(screen.queryByRole("button",{name:"Approve"})).toBeNull();
});

it("does not send a passkey to a changed plan",async()=>{
  const {connection}=setup({alreadyAccepted:true,beginDigest:"b".repeat(64)});
  mount(<GoalPlanReview approval={approvalFromRow(row)} />);
  fireEvent.click(await screen.findByRole("button",{name:"Approve with passkey"}));
  expect(await screen.findByText("This review changed. Open its current plan.")).toBeTruthy();
  expect(h.get).not.toHaveBeenCalled();
  expect(connection.query.decideApproval).not.toHaveBeenCalled();
});

it("recovers an unconfirmed decision using its same scoped proof and never asks an acknowledged owner twice",async()=>{
  const {connection}=setup({alreadyAccepted:true});
  connection.query.decideApproval.mockRejectedValueOnce(new Error("Connection interrupted"));
  mount(<GoalPlanReview approval={approvalFromRow(row)} />);
  fireEvent.click(await screen.findByRole("button",{name:"Approve with passkey"}));
  expect(screen.queryByRole("checkbox")).toBeNull();
  fireEvent.click(await screen.findByRole("button",{name:"Retry approval"}));
  await waitFor(()=>expect(connection.query.decideApproval).toHaveBeenCalledTimes(2));
  expect(await screen.findByText("Plan approved. Work is resuming.")).toBeTruthy();
  const answers=connection.query.decideApproval.mock.calls.map(([body])=>body.answer);
  expect(answers).toEqual(Array(2).fill({proof:"single-use-proof",acknowledged:false}));
  expect(h.get).toHaveBeenCalledTimes(1);
});


it("keeps an incomplete first-use disclosure from opening the authenticator", async () => {
  const { connection } = setup({missingDisclosure:true});
  mount(<GoalPlanReview approval={approvalFromRow(row)} />);
  expect(await screen.findByText(/first-use access disclosure is missing/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Approve with passkey" })).toBeNull();
  expect(h.get).not.toHaveBeenCalled();
  expect(connection.query.decideApproval).not.toHaveBeenCalled();
});
