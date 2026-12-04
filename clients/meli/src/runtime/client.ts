import {
  renderMemQLValue,
  type Connection,
  type QueryCallOptions,
  type Row,
} from "@znasllc-io/memql-sdk-core/transport";
import { record, type Data } from "../scene";
const operations = {
  inference: ["builtin", "inferenceStatus"],
  retryPlanning: ["builtin", "retryWorkPlanning"],
  history: ["query", "myAskConversationsBrowse"],
  create: ["mutation", "createAskConversation"],
  schedule: ["mutation", "createCalendarEvent"],
  transcript: ["builtin", "askConversationSnapshot"],
  openWork: ["builtin", "askWorkConversation"],
  decide: ["builtin", "decideApproval"],
  runs: ["query", "workRunSummariesForOwner"],
  approvals: ["query", "workApprovalsForOwner"],
  pipelines: ["query", "pipelineRunsBrowse"],
  pipeline: ["query", "pipelineRunForOwner"],
} as const;
interface Inputs {
  inference: Record<string, never>;
  retryPlanning: { runId: string; source: string };
  schedule: {
    eventId: string;
    title: string;
    startsAt: string;
    endsAt?: string;
    location?: string;
    notes?: string;
  };
  history: { search?: string };
  create: { requestId: string; title: string };
  transcript: { conversationId: string };
  openWork: { runId: string };
  decide: { approvalId: string; decision: string; answer?: Data };
  runs: Record<string, never>;
  approvals: Record<string, never>;
  pipelines: { search?: string };
  pipeline: { runId: string };
}
const keys: Record<keyof Inputs, readonly string[]> = {
  inference: [],
  retryPlanning: ["runId", "source"],
  schedule: ["eventId", "title", "startsAt", "endsAt", "location", "notes"],
  history: ["search"],
  create: ["requestId", "title"],
  transcript: ["conversationId"],
  openWork: ["runId"],
  decide: ["approvalId", "decision", "answer"],
  runs: [],
  approvals: [],
  pipelines: ["search"],
  pipeline: ["runId"],
};
export function bindCall<K extends keyof Inputs>(
  operation: K,
  args: Inputs[K],
) {
  const [kind, name] = operations[operation],
    items = keys[operation].flatMap((k) => {
      const v = (args as Data)[k];
      return v === undefined ? [] : [k + ": " + renderMemQLValue(v)];
    });
  return { name, text: kind + " " + name + "(" + items.join(", ") + ")" };
}
export class MeliClient {
  constructor(readonly connection: Connection) {}
  async read<K extends keyof Inputs>(
    op: K,
    args: Inputs[K],
    options: QueryCallOptions = {},
  ) {
    const { name, text } = bindCall(op, args);
    const result = await this.connection.query.executeNamed(
      name,
      text,
      options,
    );
    return {
      rows: result.rows().map(flat),
      cursor: result.meta()?.cursor ?? "",
    };
  }
}
export const flat = (r: Row): Data =>
  record(r.payload) ? { ...r, ...r.payload } : r;
export const str = (r: Data, k: string) =>
  typeof r[k] === "string" ? (r[k] as string) : "";
export const sameRow = (a: string, b: string) =>
  !!a &&
  !!b &&
  (a === b ||
    (!a.includes(":") && b.split(":").at(-1) === a) ||
    (!b.includes(":") && a.split(":").at(-1) === b));
export const runFromRow = (r: Data) => ({
  id: str(r, "id"),
  workTitle:
    str(r, "title") ||
    str(r, "workTitle") ||
    (record(r.classification) ? str(r.classification, "workTitle") : ""),
  automationName: str(r, "automationName"),
  createdAt: str(r, "createdAt"),
  startedAt: str(r, "startedAt"),
  finishedAt: str(r, "finishedAt"),
  status: str(r, "status"),
});
export const approvalFromRow = (r: Data) => ({
  id: str(r, "id"),
  runId: str(r, "runId"),
  artifactHash: str(r, "artifactHash"),
  kind: str(r, "kind"),
  question: str(r, "question"),
  requestedAt: str(r, "requestedAt"),
  createdAt: str(r, "createdAt"),
  decision: str(r, "decision"),
  status: str(r, "status"),
  subject: record(r.subject) ? r.subject : {},
});
export type Approval = ReturnType<typeof approvalFromRow>;
export const approvalIsPending = (a: Approval) => !a.decision;
export const pipelineFromRow = (r: Data) => ({
  id: str(r, "id"),
  title: str(r, "title"),
  repository: str(r, "repository"),
  sha: str(r, "sha"),
  conclusion: str(r, "conclusion"),
  status: str(r, "status"),
  queuedAt: str(r, "queuedAt"),
  startedAt: str(r, "startedAt"),
  finishedAt: str(r, "finishedAt"),
  workRunId: str(r, "workRunId"),
  stages: (Array.isArray(r.stages) ? r.stages : [])
    .filter(record)
    .map((s) => ({ name: str(s, "name"), status: str(s, "status") })),
});
export type Pipeline = ReturnType<typeof pipelineFromRow>;
