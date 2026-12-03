import { problem, type MeliMessage } from "./problems";
import { useEffect, useRef, useState } from "react";
import type { Pipeline as RunRow } from "./runtime/client";
import type { Entry } from "./Canvas";
import type { Request } from "./data";
import { record } from "./scene";

type Instruction = "investigate" | "enable" | "dismiss" | "disable";
type Receipt = {
  accepted: number;
  enabled: boolean;
  eligible: boolean;
  suppressed: boolean;
  finding: string;
  work: string;
};
const parse = (v: unknown): Receipt => {
  if (
    !record(v) ||
    typeof v.enabled !== "boolean" ||
    typeof v.accepted !== "number"
  )
    throw Error("The cluster returned an incomplete investigation receipt.");
  return {
    accepted: v.accepted,
    enabled: v.enabled,
    eligible: v.eligible === true,
    suppressed: v.suppressed === true,
    finding: typeof v.finding === "string" ? v.finding : "",
    work: typeof v.workRunId === "string" ? v.workRunId : "",
  };
};
function normalize(s: string) {
  return s
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim()
    .replace(/tests\b/g, "test");
}
// Typed requests may accept ONE investigation in the active session. Only the
// separate, explicit control below may grant repeating work.
export function requestedStage(words: string, stages: string[]): string | null {
  let text = normalize(words)
    .replace(/^(?:hey |hello )/, "")
    .replace(/^(?:please |can you |could you |would you )/, "")
    .replace(/^please /, "");
  text = text.replace(/^(?:find out |check |explain )why /, "why ");
  const matches = stages.filter((stage) => {
    const name = normalize(stage);
    return [
      "investigate " + name,
      "investigate the " + name,
      "investigate why " + name + " failed",
      "why " + name + " failed",
      "why did " + name + " fail",
      "why did the " + name + " fail",
      "why the " + name + " failed",
    ].includes(text);
  });
  if (matches.length === 1) return matches[0]!;
  return stages.length === 1 &&
    [
      "why did it fail",
      "why did this fail",
      "why did the stage fail",
      "why it failed",
      "investigate",
      "investigate this failure",
    ].includes(text)
    ? stages[0]!
    : null;
}
export function useStageInvestigations(
  request: Request,
  run: RunRow | undefined,
) {
  const id = run?.id ?? "",
    stageKey = JSON.stringify(
      run?.conclusion === "failure"
        ? run.stages.filter((s) => s.status === "failed").map((s) => s.name)
        : [],
    );
  const [state, set] = useState<Record<string, Receipt>>({}),
    [error, report] = useState<MeliMessage>(""),
    [busy, lock] = useState("");
  const active = useRef(0),
    pending = useRef(false);
  useEffect(() => {
    const token = ++active.current,
      abort = new AbortController();
    pending.current = false;
    set({});
    report("");
    lock("");
    const stages: string[] = JSON.parse(stageKey);
    if (stages.length)
      Promise.all(
        stages.map(
          async (stage) =>
            [
              stage,
              parse(
                await request(
                  "/meli/investigations",
                  "POST",
                  { runId: id, stage, decision: "state" },
                  abort.signal,
                ),
              ),
            ] as const,
        ),
      )
        .then((values) => {
          if (active.current === token && !abort.signal.aborted)
            set(Object.fromEntries(values));
        })
        .catch((e) => {
          if (active.current === token && !abort.signal.aborted)
            report(problem(e, "Meli couldn’t load this investigation."));
        });
    return () => {
      active.current++;
      abort.abort();
    };
  }, [request, id, stageKey]);
  async function decide(stage: string, decision: Instruction) {
    if (pending.current || !id || !state[stage]) return;
    pending.current = true;
    lock(stage);
    report("");
    const token = active.current;
    try {
      const receipt = parse(
        await request("/meli/investigations", "POST", {
          runId: id,
          stage,
          decision,
        }),
      );
      if (active.current === token)
        set((prev) => ({ ...prev, [stage]: receipt }));
    } catch (e) {
      if (active.current === token)
        report(problem(e, "Meli couldn’t confirm the investigation request."));
    } finally {
      if (active.current === token) {
        pending.current = false;
        lock("");
      }
    }
  }
  const entries: Entry[] = [];
  for (const [stage, r] of Object.entries(state)) {
    if (r.finding && r.work)
      entries.push({
        title: "Investigation · " + stage,
        detail: r.finding,
        kind: "answer",
      });
    else
      entries.push({
        title: "Investigate " + stage,
        detail:
          busy === stage
            ? "Opening work…"
            : "Read this failed stage’s executor evidence.",
        action: () => void decide(stage, "investigate"),
      });
    if (r.enabled)
      entries.push({
        title: "Stop automatic investigation",
        detail: stage + " · " + run?.repository,
        action: () => void decide(stage, "disable"),
      });
    else if (r.eligible && !r.suppressed)
      entries.push(
        {
          title: "Automatically investigate future failures of " + stage + "?",
          detail:
            "Only this stage in this pipeline. Read failed-step evidence.",
          action: () => void decide(stage, "enable"),
        },
        {
          title: "Dismiss this suggestion",
          action: () => void decide(stage, "dismiss"),
        },
      );
  }
  return {
    entries,
    error,
    busy,
    accept: (words: string) => {
      const stage = requestedStage(words, Object.keys(state));
      if (!stage || state[stage]?.work) return false;
      void decide(stage, "investigate");
      return true;
    },
  };
}
