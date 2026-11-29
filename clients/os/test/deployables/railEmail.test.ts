import { describe, expect, it } from "vitest";

import { railFor } from "../../src/apps/deployables/page/rail";
import { runIsMoving } from "../../src/apps/deployables/page/acts";
import { PENDING_DEPLOYMENT_STATUSES, type AnalysisReport, type DeploymentRow } from "../../src/apps/deployables/packages/rows";
import { deploymentStateWord } from "../../src/apps/deployables/words";

// The seeding_email stage (email as code) on a run's rail: drawn for a package
// that has an email/ folder, after the roll and before the files are placed,
// and never for one that has none, whose rail is the six stages it always was.

function deployment(over: Partial<DeploymentRow> = {}): DeploymentRow {
  return {
    id: "dep-1",
    packageId: "pkg-1",
    sourceVersion: "abc1234",
    status: "succeeded",
    report: { deployables: [], dslDomains: [], problems: [], ok: true },
    dslVersion: "",
    deployables: [],
    scopedTo: [],
    fromDeploymentId: "",
    snapshotArtifactId: "",
    buildLogTail: "",
    builtOn: null,
    error: null,
    requestedBy: "u-me",
    automatic: false,
    nodeId: "bff-1",
    stoppedAt: "",
    startedAt: "2026-09-01T12:00:00Z",
    finishedAt: "2026-09-01T12:00:30Z",
    heartbeatAt: "2026-09-01T12:00:25Z",
    createdAt: "2026-09-01T12:00:00Z",
    ...over,
  };
}

const withEmail = (email: AnalysisReport["email"]): AnalysisReport => ({ deployables: [], dslDomains: [], problems: [], ok: true, email });
const stages = (row: DeploymentRow) => railFor({ mode: "deploy", deployment: row }).stages;
const stage = (row: DeploymentRow, id: string) => {
  const found = stages(row).find((s) => s.id === id);
  if (found === undefined) throw new Error(`no stage ${id} on the rail`);
  return found;
};

describe("the seed stage on the rail", () => {
  it("is drawn for a package with emails, between the roll and placing the files", () => {
    const row = deployment({ report: withEmail({ templates: 2, kit: true, problems: [], synced: true, seeded: [{ path: "brand.json", outcome: "created", message: "created the brand kit" }] }) });
    expect(stages(row).map((s) => s.id)).toEqual(["analyzing", "awaiting_confirm", "building", "staging_dsl", "rolling", "seeding_email", "publishing"]);
    expect(stage(row, "seeding_email").state).toBe("done");
  });

  it("is not drawn for a package with none", () => {
    expect(stages(deployment()).map((s) => s.id)).toEqual(["analyzing", "awaiting_confirm", "building", "staging_dsl", "rolling", "publishing"]);
  });

  it("says why it was skipped: nothing changed, no organization, or a run that seeded nothing", () => {
    expect(stage(deployment({ report: withEmail({ templates: 2, kit: false, problems: [], synced: true, unchanged: 2 }) }), "seeding_email")).toMatchObject({ state: "skipped", reason: "every email is already what the organization has" });
    expect(stage(deployment({ report: withEmail({ templates: 2, kit: false, problems: [], note: "This package belongs to no organization, so its emails were not seeded." }) }), "seeding_email")).toMatchObject({ state: "skipped", reason: "This package belongs to no organization, so its emails were not seeded." });
    expect(stage(deployment({ report: withEmail({ templates: 2, kit: false, problems: [] }) }), "seeding_email")).toMatchObject({ state: "skipped", reason: "this run seeded no emails" });
  });

  it("is where a run is while it seeds, and a moving run past the roll", () => {
    const row = deployment({ status: "seeding_email", finishedAt: "", report: { ...withEmail({ templates: 1, kit: false, problems: [] }), dslDomains: [{ domain: "acme", constructs: { concept: 1 }, files: 1 }] } });
    expect(stage(row, "seeding_email").state).toBe("current");
    expect(stage(row, "rolling").state).toBe("done");
    expect(stage(row, "publishing").state).toBe("ahead");
    expect(PENDING_DEPLOYMENT_STATUSES.has("seeding_email")).toBe(true);
    expect(runIsMoving(row)).toBe(true);
    expect(deploymentStateWord("seeding_email")).toBe("Seeding emails");
  });
});
