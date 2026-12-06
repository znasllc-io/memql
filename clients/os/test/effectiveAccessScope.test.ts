import {expect,it} from "vitest";
import {
  effectiveAccessScope,
  setEffectiveCapabilities,
  clearEffectiveCapabilities,
} from "../src/system/roles";
it("preserves a session across equal grant rereads and clears it after an organization grant changes", () => {
  try {
    const a = { verb: "read", resource: "app:test", effect: "allow" as const, source: "role" as const };
    setEffectiveCapabilities([a], [{ ...a, accountId: "one" }]);
    const initial = effectiveAccessScope();
    setEffectiveCapabilities([a], [{ ...a, accountId: "one" }]);
    expect(effectiveAccessScope()).toBe(initial);
    setEffectiveCapabilities([a], [{ ...a, accountId: "two" }]);
    expect(effectiveAccessScope()).not.toBe(initial);
  } finally {
    clearEffectiveCapabilities();
  }
});
