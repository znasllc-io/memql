// What MyAccess says about the caller's reach (client approval design, step
// 1). Two flags travel beside the account list and answer different
// questions. `everyAccount` is the cluster acting for itself (the operator
// credential), which reaches every account by rule, so the list is empty and
// empty means all; it is never a person. `primaryStaff` is a person whose role
// is unscoped at admin rank or above, who reaches the primary account and the
// client accounts the list names. protojson sends nothing for a false bool,
// so each is normalised to a real boolean: absent is false, never undefined.

import test from "node:test";
import assert from "node:assert/strict";

import { accessSummaryFromWire } from "../src/client/types.js";

test("a primary person's reply carries primaryStaff beside the accounts they reach", () => {
  const summary = accessSummaryFromWire({
    requestId: "req-1",
    userId: "u-1",
    role: "developer",
    primaryStaff: true,
    accountIds: ["self", "acme"],
  });
  assert.equal(summary?.primaryStaff, true);
  assert.equal(summary?.everyAccount, false);
  assert.deepEqual(summary?.accountIds, ["self", "acme"]);
});

test("the cluster itself reaches every account and is not primary staff", () => {
  const summary = accessSummaryFromWire({
    requestId: "req-1",
    userId: "cluster:operator",
    role: "owner",
    everyAccount: true,
  });
  assert.equal(summary?.everyAccount, true);
  assert.equal(summary?.primaryStaff, false);
  assert.deepEqual(summary?.accountIds, []);
});

test("an absent flag is false, not undefined", () => {
  // A client's own member: protojson omits both false bools.
  const summary = accessSummaryFromWire({ requestId: "req-1", userId: "u-2", role: "viewer", accountIds: ["acme"] });
  assert.equal(summary?.primaryStaff, false);
  assert.equal(summary?.everyAccount, false);
});

test("session account fields survive MyAccess narrowing, and remain absent on an old engine", () => {
  const current = accessSummaryFromWire({
    requestId: "req-2",
    userId: "u-1",
    role: "owner",
    sessionAccountId: "acme",
    sessionAccountSetBy: "door",
  });
  assert.equal(current?.sessionAccountId, "acme");
  assert.equal(current?.sessionAccountSetBy, "door");
  const old = accessSummaryFromWire({ requestId: "req-3", userId: "u-1", role: "owner" });
  assert.equal("sessionAccountId" in (old ?? {}), false);
  assert.equal("sessionAccountSetBy" in (old ?? {}), false);
});
