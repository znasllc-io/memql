import { expect, it } from "vitest";
import { ShopifyRefusal, shopifyMessage, shopifyRefusalReason } from "../src/modules/connections/shopifyReply";

it("shows the engine's own reason when Connect is refused, and the fallback only without one", () => {
  const refused = new ShopifyRefusal("permission_lost");
  expect(refused.message).toBe(shopifyMessage("permission_lost"));
  expect(shopifyRefusalReason(refused, "installation_failed")).toBe("permission_lost");
  expect(shopifyRefusalReason(new Error("Shopify returned an invalid connection address."), "installation_failed")).toBe("installation_failed");
  expect(shopifyRefusalReason(undefined, "installation_failed")).toBe("installation_failed");
  expect(shopifyRefusalReason(new ShopifyRefusal(""), "installation_failed")).toBe("installation_failed");
});

it("says plainly that access is missing, without claiming it was lost", () => {
  expect(shopifyMessage("permission_lost")).toBe("You do not have access to connect this store.");
});
