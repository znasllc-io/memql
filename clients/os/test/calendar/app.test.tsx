import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { Connection, Row } from "@znasllc-io/memql-sdk-core/client";
import { CalendarApp } from "../../src/apps/calendar/CalendarApp";
import { dayLabel, eventDraft, eventFrom, eventTime, eventValues } from "../../src/apps/calendar/events";
import { dayOf } from "../../src/kit/CalendarMonth";
import { instantToLocal } from "../../src/apps/email/when";
import { disposeSessionCollections } from "../../src/live/sessionCollections";
import { CONFIRM_SETTLE_MS } from "../../src/kit/pressHold";
import { installSeededAccess } from "../seededAccess";
import { chooseOption } from "../selectControl";
import { scrollNextPage } from "../scrollNextPage";
import { rowsResult, withSession } from "../email/harness";

const session = vi.hoisted(() => ({ connection: null as unknown as Connection, linkRead: vi.fn() }));
vi.mock("../../src/apps/calendar/linkAPI", () => ({ useCallkeyLinkAPI: () => ({ active: true, call: session.linkRead }) }));
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => session.connection }));
// Set by a test to make the shared calendars' read fail.
let choicesRefusal: Error | undefined;
afterEach(() => { disposeSessionCollections(session.connection); choicesRefusal = undefined; });

const day = { year: 2026, month: 10, day: 28 };
function fixture(events: Row[] = [], role = "writer", occurrences?: Row[], nextOccurrences?: Row[], shared?: { accountId: string; events: Row[]; writable: boolean }) {
  const query = {
    calendarAccountChoices: vi.fn(async () => {
      if (choicesRefusal) throw choicesRefusal;
      return rowsResult(shared ? [{ id: shared.accountId, accountId: shared.accountId, name: "CNAS", canWrite: shared.writable, canUpdate: shared.writable, canDelete: shared.writable }] : [{}]);
    }),
    accountCalendarEventById: vi.fn(async ({ accountId, eventId }: { accountId: string; eventId: string }) => rowsResult(shared?.accountId === accountId ? shared.events.filter(event => event.id === eventId) : [])),
    createAccountCalendarEvent: vi.fn(async ({ eventId, ...fields }: { eventId: string } & Row) => shared!.events.push({ id: eventId, ...fields })),
    updateAccountCalendarEvent: vi.fn(async ({ eventId, payload }: { accountId: string; eventId: string; payload: Row }) => Object.assign(shared!.events.find(event => event.id === eventId)!, payload)),
    deleteAccountCalendarEvent: vi.fn(async ({ eventId }: { accountId: string; eventId: string }) => shared!.events.splice(shared!.events.findIndex(event => event.id === eventId), 1)),
    calendarOccurrencesInWindow: vi.fn(async ({ cursor, accountId }: { windowStart: string; windowEnd: string; cursor?: string; accountId?: string }) => {
      if (accountId) return rowsResult([{ occurrences: shared?.accountId === accountId ? shared.events.map(row => ({ ...row, occurrenceId: row.id, recurrenceStatus: row.recurrence ? "expanded" : "single" })) : [], nextCursor: "" }]);
      if (cursor) return rowsResult([{ occurrences: nextOccurrences, nextCursor: "" }]);
      return rowsResult([{ occurrences: occurrences ?? events.map(event => ({ ...event, occurrenceId: event.id, recurrenceStatus: "single" })), nextCursor: nextOccurrences ? "more-occurrences" : "" }]);
    }),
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

it("opens the chosen occurrence while mutations and edit fields refer to the original series", async () => {
  const start = new Date(2026, 9, 7, 11);
  const seed = { id: "series-1", title: "Writing group", source: "native", recurrence: "FREQ=DAILY",
    startsAt: start.toISOString(), endsAt: new Date(2026, 9, 9, 12).toISOString(), createdAt: start.toISOString() };
  // A multi-day daily event can have overlapping occurrences on a single day.
  const instances = [27, 28].map(date => ({ ...seed, occurrenceId: "series-1/" + date, recurrenceStatus: "expanded",
    startsAt: new Date(2026, 10, date, 11).toISOString(), endsAt: new Date(2026, 10, date + 2, 12).toISOString() }));
  const query = fixture([seed], "writer", instances);
  const rows = await screen.findAllByRole("button", { name: /Writing group/ });
  expect(rows).toHaveLength(2);
  expect(rows[1]!.textContent).toContain(eventTime(eventFrom(instances[1]!)));
  fireEvent.click(rows[1]!);
  await screen.findByText(dayLabel(dayOf(new Date(instances[1]!.startsAt))));
  expect(query.calendarEventById).toHaveBeenCalledWith({ eventId: seed.id }, expect.anything());
  fireEvent.click(screen.getByRole("button", { name: "Edit series" }));
  expect((screen.getByLabelText("Starts") as HTMLInputElement).value).toEqual(instantToLocal(start));
  fireEvent.change(screen.getByLabelText("Location"), { target: { value: "Library" } });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(query.updateCalendarEvent).toHaveBeenCalledWith({ eventId: seed.id, payload: { location: "Library" } }));
  expect(query.calendarOccurrencesInWindow.mock.calls.at(-1)?.[0].windowStart).toBe(query.calendarOccurrencesInWindow.mock.calls[0]?.[0].windowStart);
  fireEvent.click((await screen.findAllByRole("button", { name: /Writing group/ }))[0]!);
  fireEvent.click(await screen.findByRole("button", { name: "Delete series" }));
  await screen.findByText(/Remove every occurrence/);
  expect(query.deleteCalendarEvent).not.toHaveBeenCalled();
  await waitFor(() => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm deletion" }));
    expect(query.deleteCalendarEvent).toHaveBeenCalledWith({ eventId: seed.id });
  });
});

it("shows an unsupported rule as an undated notice, keeps its details accessible and preserves its explicit start", async () => {
  const seed = { id: "series-2", title: "On-call reminders", source: "native", startsAt: "2026-11-01T12:00:00Z",
    recurrence: "DTSTART:20261101T120000Z\nRRULE:FREQ=MINUTELY" };
  fixture([seed], "writer", [{ ...seed, occurrenceId: "series-2/unsupported", recurrenceStatus: "unsupported", startsAt: "", endsAt: "" }]);
  const entry = await screen.findByRole("button", { name: /On-call reminders/ });
  expect(entry.textContent).toContain("Dates unavailable");
  expect(entry.textContent).not.toContain(eventTime(eventFrom(seed)));
  fireEvent.click(entry);
  await screen.findByText("Series starts");
  expect(screen.queryByText("Invalid Date")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Edit series" }));
  expect(screen.getByLabelText("Starts").matches(":disabled")).toBe(true);
  expect(screen.getByLabelText("Title").matches(":enabled")).toBe(true);
});

it("retains the series wall-clock offset when rescheduling a rule with an implicit start", () => {
  const series = eventFrom({ id: "evening", recurrence: "FREQ=WEEKLY;BYDAY=WE", startsAt: "2026-12-02T22:00:00-08:00" });
  const target = new Date("2026-12-03T23:00:00-08:00");
  const value = eventValues({ ...eventDraft(day, series), start: instantToLocal(target) }, series).value;
  expect(value?.startsAt).toBe("2026-12-03T23:00:00-08:00");
});

it("continues a sparse source page before declaring the day empty", async () => {
  const row = { id: "point", title: "Evening reminder", startsAt: "2026-11-28T23:00:00Z", occurrenceId: "point@evening", recurrenceStatus: "expanded" };
  const query = fixture([], "writer", [], [row]);
  await waitFor(() => expect(document.querySelector(".os-next-page-sentinel")).toBeTruthy());
  expect(screen.queryByText("No events")).toBeNull();
  await scrollNextPage();
  await screen.findByRole("button", { name: /Evening reminder/ });
  expect(query.calendarOccurrencesInWindow.mock.calls.at(-1)?.[0]).toMatchObject({ cursor: "more-occurrences" });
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

it("reads and edits the selected shared calendar, leaving matching personal ids alone", async () => {
  const id = "same-id", accountId = "v1:accounts:account:cnas";
  const startsAt = new Date().toISOString();
  const shared = { accountId, writable: true, events: [{ id, title: "CNAS weekly", startsAt, recurrence: "FREQ=WEEKLY" }] };
  const query = fixture([{ id, startsAt, title: "Personal event" }], "writer", undefined, undefined, shared);
  await screen.findByRole("button", { name: /Personal event/ });
  chooseOption(await screen.findByRole("combobox", { name: "Calendar" }), "CNAS");
  fireEvent.click(await screen.findByRole("button", { name: /CNAS weekly/ }));
  expect(screen.queryByText("Personal event")).toBeNull();
  fireEvent.click(await screen.findByRole("button", { name: "Edit series" }));
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Updated CNAS series" } });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(query.updateAccountCalendarEvent).toHaveBeenCalledWith({ accountId, eventId: id, payload: { title: "Updated CNAS series" } }));
  fireEvent.click(await screen.findByRole("button", { name: /Updated CNAS series/ }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete series" }));
  await waitFor(() => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm deletion" }));
    expect(query.deleteAccountCalendarEvent).toHaveBeenCalledWith({ accountId, eventId: id });
  });
  await screen.findByText("No events");
  fireEvent.click(screen.getByRole("button", { name: "Add event" }));
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Team meeting" } });
  await new Promise(resolve => setTimeout(resolve, CONFIRM_SETTLE_MS + 10));
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  await new Promise(resolve => setTimeout(resolve, CONFIRM_SETTLE_MS + 10));
  fireEvent.click(screen.getByRole("button", { name: "Add event" }));
  await waitFor(() => expect(query.createAccountCalendarEvent).toHaveBeenCalledWith(expect.objectContaining({ accountId, title: "Team meeting" })));
  await screen.findByRole("button", { name: /Team meeting/ });
  chooseOption(screen.getByRole("combobox", { name: "Calendar" }), "Personal calendar");
  await screen.findByRole("button", { name: /Personal event/ });
  expect(query.accountCalendarEventById).toHaveBeenCalledWith({ accountId, eventId: id }, expect.anything());
  expect(query.updateCalendarEvent).not.toHaveBeenCalled();
  expect(query.deleteCalendarEvent).not.toHaveBeenCalled();
  expect(query.createCalendarEvent).not.toHaveBeenCalled();
});

it("opens a read-only shared calendar and offers only the permitted actions", async () => {
  const accountId = "cnas";
  const query = fixture([], "reader", undefined, undefined, { accountId, writable: false, events: [{ id: "shared", title: "Office hours", startsAt: new Date().toISOString() }] });
  chooseOption(await screen.findByRole("combobox", { name: "Calendar" }), "CNAS");
  fireEvent.click(await screen.findByRole("button", { name: /Office hours/ }));
  await screen.findByRole("heading", { name: "Office hours" });
  expect(query.accountCalendarEventById).toHaveBeenCalledWith({ accountId, eventId: "shared" }, expect.anything());
  expect(screen.queryByRole("button", { name: /Edit event|Delete event|Add event/ })).toBeNull();
});

it("leaves an unassigned primary operator on the personal calendar", async () => {
  const query = fixture([], "owner");
  await screen.findByText("No events");
  expect(query.calendarAccountChoices).toHaveBeenCalled();
  expect(screen.queryByRole("combobox", { name: "Calendar" })).toBeNull();
  expect(query.calendarOccurrencesInWindow.mock.calls.every(([args]) => !args.accountId)).toBe(true);
});

it("opens a personal event quietly when the choices builtin returns an empty node map", async () => {
  const event = { id: "personal", title: "Studio time", startsAt: new Date().toISOString() };
  const query = fixture([event]);
  fireEvent.click(await screen.findByRole("button", { name: /Studio time/ }));
  await screen.findByRole("heading", { name: "Studio time" });
  expect(query.calendarEventById).toHaveBeenCalledWith({ eventId: "personal" }, expect.anything());
  expect(screen.queryByText("Could not read shared calendars.")).toBeNull();
  expect(screen.queryByRole("combobox", { name: "Calendar" })).toBeNull();
});

it("says a refused read of the shared calendars beneath the Head and keeps the personal agenda", async () => {
  choicesRefusal = new Error("The calendars could not be read.");
  const event = { id: "personal", title: "Studio time", startsAt: new Date().toISOString() };
  const query = fixture([event]);
  const notice = await screen.findByText("Could not read shared calendars.");
  // The section opens with its Head; the notice follows the agenda's controls.
  expect(screen.getByRole("button", { name: "Today" }).compareDocumentPosition(notice) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(screen.queryByRole("combobox", { name: "Calendar" })).toBeNull();
  fireEvent.click(await screen.findByRole("button", { name: /Studio time/ }));
  await screen.findByRole("heading", { name: "Studio time" });
  expect(query.calendarOccurrencesInWindow.mock.calls.every(([args]) => !args.accountId)).toBe(true);
});
