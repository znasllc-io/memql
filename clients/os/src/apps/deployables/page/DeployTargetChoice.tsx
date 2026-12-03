import { Caption } from "../../../kit";
import type { Refusal } from "../packages/actions";
import { ProblemNotice } from "../packages/ReportView";

export interface DeployChoice {
  blocked: string;
  refusal: Refusal | null;
}

export function DeployTargetChoice({ blocked, refusal }: DeployChoice) {
  return <>
    <Caption>{blocked || "This version will deploy to the sandbox for review."}</Caption>
    {refusal ? <ProblemNotice problem={{ ...refusal, fatal: true }} tone="error" /> : null}
  </>;
}
