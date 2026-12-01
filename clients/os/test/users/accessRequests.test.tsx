import { scrollNextPage } from "../scrollNextPage";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { readTheBar } from "../readTheBar";
import { chooseOption, openSelect } from "../selectControl";
const h = vi.hoisted(() => ({ rows: [] as Record<string, string>[], review: vi.fn(), access: {} as Record<string, unknown> }));
// What the account directory and the reviewer's standing in the chosen account answer.
vi.mock("../../src/apps/accounts/tie", () => ({ useAccountOptionsFeed: () => ({ state: "ready", error: "", accounts: [
  { id: "self", name: "Our Studio", status: "active" },
  { id: "acme", name: "Acme", status: "active" }, { id: "old", name: "Old Co", status: "archived" }] }) }));
vi.mock("../../src/apps/accounts/useAccountAccess", () => ({ useAccountAccess: (accountId: string) => ({ value: accountId ? { accountId, primary: accountId === "self", people: [], ...h.access } : null, error: "", loading: false, busy: false, reload: () => {}, change: async () => false, readAt: "" }) }));
vi.mock("@znasllc-io/memql-sdk-core/identityadmin", () => ({ IdentityAdminClient: class { reviewAccessRequest = h.review; } }));
const connection = { dispatcher: {}, subscriptions: null, query: { pendingAccessRequests: vi.fn(async (args: {search?:string}, opts?: {cursor?:string}) => {
 const values=h.rows.filter(row=>!args.search||[row.name,row.email,row.additionalContext].some(value=>value?.toLowerCase().includes(args.search!.toLowerCase())));
 const offset=Number(opts?.cursor||0);
 return {rows:()=>values.slice(offset,offset+10),meta:()=>({cursor:offset+10<values.length?String(offset+10):""})};
}) } };
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => connection }));
import { disposeSessionCollections } from "../../src/live/sessionCollections";
import type { Connection } from "@znasllc-io/memql-sdk-core/client";
import { AccessRequestsSection } from "../../src/apps/users/AccessRequestsSection";

afterEach(cleanup);
beforeEach(() => {
  disposeSessionCollections(connection as unknown as Connection);
  connection.query.pendingAccessRequests.mockClear();
  h.rows = [{ id: "request-1", name: "Ada", email: "ada@team.test", status: "pending", additionalContext: "Help with our project" }];
  h.access = { actorRole: "owner", canReplaceOwner: false };
  h.review.mockReset().mockResolvedValue({ message: "Invitation issued and emailed.", url: "https://identity.test/invitation?token=example", emailSent: true, emailError: "" });
});
it("keeps review controls unavailable to a viewer without user-management authority", async () => {
  render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="developer" canReview={false} />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  expect(screen.getByText("An owner or admin can approve or reject this request.")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Approve and invite" })).toBeNull();
  expect(h.review).not.toHaveBeenCalled();
});
it("opens a request, requires a rejection note, and submits its verified ID", async () => {
  render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
  fireEvent.change(screen.getByRole("textbox", { name: "Review note" }), { target: { value: "No available access" } });
  // Reject just joined the bar, and a bar that has just changed takes no press for a moment.
  await readTheBar();
  fireEvent.click(screen.getByRole("button", { name: "Reject" }));
  await waitFor(() => expect(h.review).toHaveBeenCalledWith("request-1", "reject", "", "No available access"));
});
it("shows the delivered invitation once and keeps a failed review available to retry", async () => {
  h.review.mockRejectedValueOnce(new Error("The connection was interrupted."));
  render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  chooseOption(screen.getByRole("combobox", { name: "Account to join" }), "Acme");
  chooseOption(screen.getByRole("combobox", { name: "Role in the account" }), "Admin");
  await readTheBar();
  fireEvent.click(screen.getByRole("button", { name: "Approve and invite" }));
  await screen.findByText("The connection was interrupted.");
  fireEvent.click(screen.getByRole("button", { name: "Approve and invite" }));
  await screen.findByText("Invitation issued and emailed.");
  expect(screen.queryByRole("button", { name: "Approve and invite" })).toBeNull();
  expect(h.review).toHaveBeenLastCalledWith("request-1", "approve", "", "", {}, { accountId: "acme", accountRole: "admin" });
});

// "Approve and invite" waits for BOTH choices, and offers only the roles the
// reviewer may give in the chosen account (Task E3; C3 holds the rules).
it("offers Approve and invite only once an account and a role are chosen", async () => {
  render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  expect(screen.queryByRole("button", { name: "Approve and invite" })).toBeNull();
  chooseOption(screen.getByRole("combobox", { name: "Account to join" }), "Acme");
  expect(screen.queryByRole("button", { name: "Approve and invite" })).toBeNull();
  chooseOption(screen.getByRole("combobox", { name: "Role in the account" }), "Member");
  await readTheBar();
  expect(screen.getByRole("button", { name: "Approve and invite" })).toBeTruthy();
});
it("offers only the roles below the reviewer's own in that account, and Owner only to who may replace it", async () => {
  h.access = { actorRole: "admin", canReplaceOwner: false };
  const { unmount } = render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  chooseOption(screen.getByRole("combobox", { name: "Account to join" }), "Acme");
  let list = within(openSelect(screen.getByRole("combobox", { name: "Role in the account" })));
  expect(list.getAllByRole("option").map(o => o.textContent)).toEqual(["Choose a role", "Member", "Viewer"]);
  unmount(); cleanup();
  h.access = { actorRole: "", canReplaceOwner: true };
  render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  chooseOption(screen.getByRole("combobox", { name: "Account to join" }), "Acme");
  list = within(openSelect(screen.getByRole("combobox", { name: "Role in the account" })));
  expect(list.getAllByRole("option").map(o => o.textContent)).toEqual(["Choose a role", "Owner"]);
});
it("keeps an archived account out of the choices", async () => {
  render(<AccessRequestsSection catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  const list = within(openSelect(screen.getByRole("combobox", { name: "Account to join" })));
  expect(list.queryByRole("option", { name: /Old Co/ })).toBeNull();
});


it("pages access requests and restores rows without another read", async () => {
 h.rows=Array.from({length:25},(_,n)=>({id:`request-${n}`,name:`Person ${n}`,email:`person${n}@test.invalid`,status:"pending",additionalContext:"Needs access"}));
 const props={catalog:{roles:[],grants:[],state:"ready" as const,error:"",reload:()=>{}},viewerRole:"owner",canReview:true};
 let view=render(<AccessRequestsSection {...props}/>);await screen.findByRole("button",{name:/^Person 9(?: |$)/});expect(screen.queryByRole("button",{name:/^Person 10(?: |$)/})).toBeNull();
 await scrollNextPage();await screen.findByRole("button",{name:/^Person 19(?: |$)/});
 view.unmount();view=render(<AccessRequestsSection {...props}/>);expect(screen.getByRole("button",{name:/^Person 19(?: |$)/})).toBeTruthy();expect(connection.query.pendingAccessRequests).toHaveBeenCalledTimes(2);
 fireEvent.click(screen.getByRole("button",{name:"Search access requests"}));fireEvent.change(screen.getByRole("textbox",{name:"Search access requests"}),{target:{value:"person24"}});
 await screen.findByRole("button",{name:/^Person 24(?: |$)/});expect(connection.query.pendingAccessRequests).toHaveBeenLastCalledWith({search:"person24"},expect.anything());view.unmount();
});

// REVIEW R4, FINDING 5. An approval issues an invitation, and the identity node
// takes on the primary account a role of the cluster's own ladder and derives
// the account role from it (C3's table, E1): an empty cluster role there, a
// role scoped to a client, or an account role that is not the one the cluster
// role means is refused. So the primary account asks for one cluster role and
// sends no account role, and a client account offers Viewer or its own roles.
// The "internal team defaults" choice is gone: on the primary account it was
// always refused, and on a client account it meant Viewer.
const rung = (slug: string, name: string, rank: number, accountId = "") => ({ id: `role-${slug}`, slug, name, rank, accountId, active: true, predefined: accountId === "", aliases: [], description: "" });
const ladderCatalog = () => ({
  roles: [rung("owner", "Owner", 400), rung("developer", "Developer", 300), rung("admin", "Admin", 200), rung("user", "Member", 100), rung("viewer", "Viewer", 50), rung("acme-editor", "Acme editor", 75, "acme")],
  grants: [{ id: "grant-1", roleSlug: "owner", verb: "create", resourceType: "admission", effect: "allow" as const, predefined: true, active: true }],
  state: "ready" as const, error: "", reload: () => {},
});
it("on the primary account asks for a role of the cluster's own ladder, sends no account role, and offers no default it would refuse", async () => {
  render(<AccessRequestsSection catalog={ladderCatalog() as never} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  chooseOption(screen.getByRole("combobox", { name: "Account to join" }), "Our Studio");
  expect(screen.queryByRole("combobox", { name: "Role in the account" })).toBeNull();
  const options = within(openSelect(screen.getByRole("combobox", { name: "Role" }))).getAllByRole("option");
  expect(options.map(o => o.textContent)).toEqual(["Choose a role", "Owner", "Developer", "Admin", "Member", "Viewer"]);
  expect(options.some(o => /internal team defaults/i.test(o.textContent ?? ""))).toBe(false);
  expect(options.find(o => o.textContent === "Owner")!.getAttribute("aria-disabled")).toBe("true");
  await readTheBar();
  expect(screen.queryByRole("button", { name: "Approve and invite" })).toBeNull();
  chooseOption(screen.getByRole("combobox", { name: "Role" }), "Admin");
  await readTheBar();
  fireEvent.click(screen.getByRole("button", { name: "Approve and invite" }));
  await waitFor(() => expect(h.review).toHaveBeenCalledWith("request-1", "approve", "admin", "", {}, { accountId: "self", accountRole: "" }));
});
it("on a client account offers Viewer or that account's own roles as the cluster role, never the cluster's ladder", async () => {
  render(<AccessRequestsSection catalog={ladderCatalog() as never} viewerRole="owner" canReview />);
  fireEvent.click(await screen.findByRole("button", { name: /Ada/ }));
  chooseOption(screen.getByRole("combobox", { name: "Account to join" }), "Acme");
  const options = within(openSelect(screen.getByRole("combobox", { name: "Cluster role" }))).getAllByRole("option");
  expect(options.map(o => o.textContent)).toEqual(["Viewer", "Acme editor"]);
  chooseOption(screen.getByRole("combobox", { name: "Role in the account" }), "Member");
  chooseOption(screen.getByRole("combobox", { name: "Cluster role" }), "Acme editor");
  await readTheBar();
  fireEvent.click(screen.getByRole("button", { name: "Approve and invite" }));
  await waitFor(() => expect(h.review).toHaveBeenCalledWith("request-1", "approve", "acme-editor", "", {}, { accountId: "acme", accountRole: "member" }));
});
