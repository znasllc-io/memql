import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { Connection, Row } from "@znasllc-io/memql-sdk-core/client";
import { CalendarApp } from "../../src/apps/calendar/CalendarApp";
import { eventDraft, eventFrom, eventValues } from "../../src/apps/calendar/events";
import { disposeSessionCollections } from "../../src/live/sessionCollections";
import { CONFIRM_SETTLE_MS } from "../../src/kit/pressHold";
import { installSeededAccess } from "../seededAccess";
import { rowsResult, withSession } from "../email/harness";

const session = vi.hoisted(() => ({ connection: null as unknown as Connection, linkRead: vi.fn() }));
vi.mock("../../src/apps/calendar/linkAPI", () => ({ useCallkeyLinkAPI: () => ({ active: true, call: session.linkRead }) }));
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => session.connection }));
afterEach(() => { disposeSessionCollections(session.connection); });

const day = { year: 2026, month: 10, day: 28 };
function fixture(events: Row[] = [], role = "writer") {
  const query = {
    eventsInWindow: vi.fn(async () => rowsResult(events)),
    calendarEventById: vi.fn(async ({ eventId }: { eventId: string }) => rowsResult(events.filter(event => event.id === eventId))),
    createCalendarEvent: vi.fn(async ({ eventId, ...fields }: { eventId: string } & Row) => { events.push({ id: eventId, source: "native", ...fields }); }),
    updateCalendarEvent: vi.fn(async ({ eventId, payload }: { eventId: string; payload: Row }) => Object.assign(events.find(event => event.id === eventId)!, payload)),
    deleteCalendarEvent: vi.fn(async ({ eventId }: { eventId: string }) => { events.splice(events.findIndex(e => e.id === eventId), 1); }),
  };
  session.connection = { query, status: "connected" } as unknown as Connection;
  installSeededAccess(role);
  const content = (sectionId: string) => withSession(<CalendarApp sectionId={sectionId} navigate={() => {}} askContext={() => {}} />, { role });
  session.linkRead.mockReset().mockResolvedValue({ links: [] });
  const view = render(content("agenda"));
  return { ...query, section: (sectionId: string) => view.rerender(content(sectionId)) };
}

it("creates, renames and removes a personal event through the agenda", async () => {
  const query = fixture();
  await screen.findByText("No events");
  fireEvent.click(screen.getByRole("button", { name: "Add event" }));
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Studio review" } });
  await new Promise(resolve => setTimeout(resolve, CONFIRM_SETTLE_MS + 10));
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  await new Promise(resolve => setTimeout(resolve, CONFIRM_SETTLE_MS + 10));
  fireEvent.click(screen.getByRole("button", { name: "Add event" }));
  await waitFor(() => expect(query.createCalendarEvent).toHaveBeenCalledTimes(1));
  expect(query.createCalendarEvent.mock.calls[0]![0]).toMatchObject({ title: "Studio review", allDay: false, eventId: expect.any(String) });
  fireEvent.click(await screen.findByRole("button", { name: /Studio review/ }));
  fireEvent.click(await screen.findByRole("button", { name: "Edit event" }));
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Design review" } });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(query.updateCalendarEvent.mock.calls[0]?.[0].payload).toEqual({ title: "Design review" }));
  fireEvent.click(await screen.findByRole("button", { name: /Design review/ }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete event" }));
  expect(query.deleteCalendarEvent).not.toHaveBeenCalled();
  await waitFor(() => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm deletion" }));
    expect(query.deleteCalendarEvent).toHaveBeenCalledTimes(1);
  });
  await screen.findByText("No events");
});

it("keeps externally managed bookings readable without offering local edits", async () => {
  const event = { id: "booking-1", title: "Booked call", startsAt: new Date().toISOString(), source: "externalSync", externalRef: "callkey:booking-1" };
  fixture([event], "writer");
  fireEvent.click(await screen.findByRole("button", { name: /Booked call/ }));
  await screen.findByText(/Manage this booking in Callkey/);
  expect(screen.queryByRole("button", { name: "Edit event" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Delete event" })).toBeNull();
});

it("preserves a draft when the user visits Calendar settings", async () => {
  const ui = fixture();
  await screen.findByText("No events");
  fireEvent.click(screen.getByRole("button", { name: "Add event" }));
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Draft meeting" } });
  ui.section("settings");
  await screen.findByText("Linked Callkeys");
  ui.section("agenda");
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Draft meeting");
  expect(ui.createCalendarEvent).not.toHaveBeenCalled();
});

it.each(["active", "detached", "unavailable"])("allows removing a synced event only after verifying its grant is detached (%s)", async state => {
  fixture([{ id: "projected", title: "Synced call", source: "externalSync", externalRef: "callkey:booking:grant-id", startsAt: new Date().toISOString() }]);
  if (state === "unavailable") session.linkRead.mockRejectedValue(new Error("Cannot establish link state"));
  else session.linkRead.mockResolvedValue({ links: state === "active" ? [{ id: "grant-id" }] : [] });
  fireEvent.click(await screen.findByRole("button", { name: /Synced call/ }));
  await waitFor(() => expect(session.linkRead).toHaveBeenCalledWith("links"));
  expect(screen.queryByRole("button", { name: "Edit event" })).toBeNull();
  if (state === "detached") await screen.findByRole("button", { name: "Delete event" });
  else expect(screen.queryByRole("button", { name: "Delete event" })).toBeNull();
});

it("does not offer writers’ actions to a reader", async () => {
  fixture([{ id: "mine", title: "Personal reminder", source: "native", startsAt: new Date().toISOString() }], "reader");
  expect(screen.queryByRole("button", { name: "Add event" })).toBeNull();
  fireEvent.click(await screen.findByRole("button", { name: /Personal reminder/ }));
  await screen.findByText("Time zone");
  expect(screen.queryByRole("button", { name: "Edit event" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Delete event" })).toBeNull();
});

it("uses exclusive local midnights for multi-day events, preserves point reminders and rejects inverted times", () => {
  const draft = eventDraft(day);
  const spanning = eventValues({ ...draft, allDay: true, lastDay: { ...day, day: 30 } });
  expect(spanning.value?.startsAt).toEqual(new Date(2026, 10, 28).toISOString());
  expect(spanning.value?.endsAt).toEqual(new Date(2026, 11, 1).toISOString());
  expect(eventValues({ ...draft, end: "" }).value?.endsAt).toBeUndefined();
  expect(eventValues({ ...draft, end: draft.start }).error).toBeTruthy();
  const legacy = eventFrom({ id: "old", source: "native", allDay: true, startsAt: "2026-11-28T00:00:00+02:00" });
  const legacyEdit = eventValues({ ...eventDraft(day, legacy), title: "Rename only" }, legacy);
  expect(legacyEdit.value?.startsAt).toBe(legacy.startsAt);
  expect(legacyEdit.value?.endsAt).toBeUndefined();
});
