import { beforeEach, describe, expect, it } from "vitest";

import { NO_PARTS, partsForOrganization } from "../../src/apps/deployables/parts";
import { clearEffectiveCapabilities, holds, holdsForOrganization, setEffectiveCapabilities, type OrganizationCapability } from "../../src/system/roles";
import { seededAccessFor } from "../seededAccess";

// A ROW WITH NO ORGANIZATION KEEPS THE GLOBAL CONTRACT (client approval
// design, step 1). Since the client boundary, a primary person's scope is the
// primary account and the client accounts that admitted them, so the engine
// answers their decisions per organization and the shell holds organization
// entries for them. A deployable from before organization attribution names no
// organization, and the engine judges an act on it by the global decision
// (organization_action_capabilities.go, "Untied historic resources keep the
// global capability contract"). Asked about "", the organization entries have
// nothing to say, and reading their silence as a refusal took every control
// off an untied deployable the moment staff had organization answers.

const ORGANIZATIONS: OrganizationCapability[] = ["self", "acme"].flatMap((accountId) =>
  [["read", "data"], ["read", "app:deployables"], ["update", "data"], ["execute", "app:deployables/deploy"]].map(([verb, resource]) => ({
    accountId,
    verb: verb!,
    resource: resource!,
    effect: accountId === "self" ? ("allow" as const) : ("deny" as const),
  })),
);

beforeEach(() => clearEffectiveCapabilities());

describe("holdsForOrganization", () => {
  it("answers a row with no organization from the global set once organization answers are installed", () => {
    setEffectiveCapabilities(
      [
        { verb: "update", resource: "data", effect: "allow", source: "role" },
        { verb: "execute", resource: "app:deployables/publish", effect: "deny", source: "group" },
      ],
      ORGANIZATIONS,
    );
    expect(holdsForOrganization("", "update", "data")).toBe(holds("update", "data"));
    expect(holdsForOrganization("", "update", "data")).toBe(true);
    // The global answer, whatever it is: a deny is a deny, and a pair the set
    // never named is not held.
    expect(holdsForOrganization("", "execute", "app:deployables/publish")).toBe(false);
    expect(holdsForOrganization("", "delete", "data")).toBe(false);
    // A named organization is still answered by its own entries alone: the
    // global allow does not lift acme's deny, and self keeps its allow.
    expect(holdsForOrganization("acme", "update", "data")).toBe(false);
    expect(holdsForOrganization("self", "update", "data")).toBe(true);
    // An organization nobody answered for holds nothing.
    expect(holdsForOrganization("foreign", "update", "data")).toBe(false);
  });

  it("keeps an untied deployable's controls for a primary developer who has organization answers", () => {
    setEffectiveCapabilities(seededAccessFor("developer"), ORGANIZATIONS);
    const untied = partsForOrganization("", NO_PARTS);
    expect(untied.deploy).toBe(true);
    expect(untied.publish).toBe(holds("execute", "app:deployables/publish"));
    // The parts of a named organization stay that organization's.
    expect(partsForOrganization("self", NO_PARTS).deploy).toBe(true);
    expect(partsForOrganization("acme", NO_PARTS).deploy).toBe(false);
  });

  it("gives a row with no organization nothing a global set without the pair would not", () => {
    setEffectiveCapabilities([], ORGANIZATIONS);
    expect(holdsForOrganization("", "update", "data")).toBe(false);
    expect(partsForOrganization("", NO_PARTS).deploy).toBe(false);
  });
});
