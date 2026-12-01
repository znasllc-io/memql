import { useEffect, useId, useState, type ReactNode } from "react";
import { CalendarDays, CircleHelp, Clock, Repeat2 } from "lucide-react";
import { refusalSentence, type QueryClient } from "@znasllc-io/memql-sdk-core/client";
import { useSession } from "../../chrome/access";
import { AddButton } from "../../kit/AddButton";
import { AutoRefresh, Button, Details, DetailsSection, EmptyState, Fact, Facts, Head, LiveList, LoadMore, Notice, RecordRow, Select, SettingRow, holds, useLiveView } from "../../kit";
import { CalendarMonth, compareDays, dayOf, type CalendarDay } from "../../kit/CalendarMonth";
import { InPlaceAsk } from "../../kit/pressHold";
import { LiveReadVisibility } from "../../live/useGraphRevision";
import { useOsConnection } from "../../live/connection";
import { useLiveCollection, usePagedCollection } from "../../live/useLiveCollection";
import { flatten } from "../../kit/rows";
import { onGrantWritten } from "../../system/roles";
import { AppLogsSection } from "../../logs/AppLogsSection";
import type { OsAppProps } from "../../system/registry";
import { browserZone } from "../email/when";
import { CallkeyLinks } from "./CallkeyLinks";
import { useCallkeyLinkAPI, type CallkeyLink } from "./linkAPI";
import { EventEditor } from "./EventEditor";
import { EVENT_CONCEPT, FIRST_DAY, LAST_DAY, dayLabel, dayWindow, eventFrom, eventTime, occurrencePage, type CalendarEvent, type CalendarOccurrence } from "./events";
import "./calendar.css";

export function CalendarApp({ sectionId, windowVisible = true, intent, consumeIntent }: OsAppProps) {
  const owner = useSession().access?.userId ?? "";
  const agenda = sectionId === "agenda" || !sectionId;
  return <>
    <div hidden={!agenda}><LiveReadVisibility.Provider value={windowVisible && agenda}>
      <CalendarAgenda key={owner} owner={owner} />
    </LiveReadVisibility.Provider></div>
    {sectionId === "logs" && <AppLogsSection app="calendar" subjectConcepts={[EVENT_CONCEPT]} intent={intent} consumeIntent={consumeIntent} />}
    {sectionId === "settings" && <div className="os-app-stack"><Head title="Settings" /><Details>
      <DetailsSection title="Calendar"><SettingRow label="Local time zone">{browserZone()}</SettingRow></DetailsSection>
      <CallkeyLinks key={owner} />
    </Details></div>}
  </>;
}

const ACCOUNT_EVENT_CONCEPT = "v1:calendar:accountCalendarEvent";
interface AccountCalendar { accountId: string; name: string; canWrite: boolean; canUpdate: boolean; canDelete: boolean }

function CalendarAgenda({ owner }: { owner: string }) {
  const pickerId = useId();
  const [accountId, setAccountId] = useState("");
  const [day, setDay] = useState(() => dayOf(new Date()));
  const choices = useLiveCollection<AccountCalendar>(owner ? `calendar:${owner}:account-choices` : null, conn => ({
    concept: ACCOUNT_EVENT_CONCEPT, actions: [], rowId: row => row.accountId, paged: false,
    seed: async (_cursor, signal) => {
      const result = await conn.query.calendarAccountChoices({}, { signal });
      const wireRows = result.rows();
      // The bridge can encode an empty builtin node map as one empty object.
      if (wireRows.length === 1 && Object.keys(wireRows[0]!).length === 0) return { rows: [], nextCursor: "" };
      const rows = wireRows.map(raw => {
        const row = flatten(raw);
        if (typeof row.accountId !== "string" || !row.accountId || typeof row.name !== "string") throw new Error("A shared calendar could not be identified.");
        return { accountId: row.accountId, name: row.name, canWrite: row.canWrite === true, canUpdate: row.canUpdate === true, canDelete: row.canDelete === true };
      });
      return { rows, nextCursor: "" };
    },
  }), { cacheReleased: false });
  useEffect(() => onGrantWritten(() => choices.reseed()), [choices.reseed]);
  const options = choices.snapshot.rows;
  const selected = options.find(row => row.accountId === accountId);
  const picker = (options.length > 0 || accountId) && <Select id={pickerId} label="Calendar" tone="quiet" value={accountId} onChange={setAccountId}>
    <option value="">Personal calendar</option>
    {options.map(row => <option key={row.accountId} value={row.accountId}>{row.name}</option>)}
  </Select>;
  if (accountId && (!selected || choices.snapshot.error || choices.snapshot.state !== "live")) return <div className="os-app-stack">
    <Head title="Calendar">{picker}</Head>
    <Notice tone="warn" sentence="This shared calendar is unavailable." detail={choices.snapshot.error || undefined}>
      <Button onClick={choices.reseed}>Refresh calendars</Button><Button onClick={() => setAccountId("")}>Personal calendar</Button>
    </Notice>
  </div>;
  // The section opens with its Head (DESIGN.md rule 1), so a failed read of
  // the shared calendars is said beneath it, on the personal agenda.
  const choicesNotice = choices.snapshot.error ? <Notice tone="warn" sentence="Could not read shared calendars." detail={refusalSentence(choices.snapshot.error)}><Button onClick={choices.reseed}>Try again</Button></Notice> : null;
  return <Agenda key={accountId || "personal"} owner={owner} account={selected} picker={picker || null} notice={choicesNotice} day={day} setDay={setDay} />;
}

function Agenda({ owner, account, picker, notice, day, setDay }: { owner: string; account?: AccountCalendar; picker: ReactNode; notice: ReactNode; day: CalendarDay; setDay: (day: CalendarDay) => void }) {
  const connection = useOsConnection();
  const today = dayOf(new Date());
  const accountId = account?.accountId;
  const concept = account ? ACCOUNT_EVENT_CONCEPT : EVENT_CONCEPT;
  const [calendarReset, setCalendarReset] = useState(0);
  const [adding, setAdding] = useState(false);
  const [selected, setSelected] = useState<CalendarOccurrence>();
  const [editing, setEditing] = useState<CalendarEvent>();
  const window = dayWindow(day);
  const scope = JSON.stringify([owner, accountId ?? null]);
  const key = `calendar:${scope}:${window.windowStart}`;
  const feed = usePagedCollection<CalendarOccurrence>(owner ? key : null, conn => ({
    concept, actions: [], rowId: occurrence => occurrence.occurrenceId,
    seed: async (cursor, signal) => {
      const result = await conn.query.calendarOccurrencesInWindow({ ...window, ...(accountId ? { accountId } : {}), cursor: cursor || undefined }, { signal });
      return occurrencePage(result.rows()[0]);
    },
  }), { cacheReleased: !account });
  const detail = useLiveCollection<CalendarEvent>(owner && selected ? `calendar:${scope}:event:${selected.id}` : null, conn => ({
    concept, actions: [], paged: false,
    seed: async (_cursor, signal) => {
      const eventId = selected!.id;
      const result = accountId ? await conn.query.accountCalendarEventById({ accountId, eventId }, { signal })
        : await conn.query.calendarEventById({ eventId }, { signal });
      return { rows: result.rows().map(eventFrom), nextCursor: "" };
    },
  }), { cacheReleased: !account });
  const view = useLiveView(feed.source, key, rows => [...rows].sort((a, b) =>
    Number(a.recurrenceStatus === "unsupported") - Number(b.recurrenceStatus === "unsupported") ||
    Number(b.allDay) - Number(a.allDay) || Date.parse(a.startsAt) - Date.parse(b.startsAt) || a.title.localeCompare(b.title)));
  const back = () => { setSelected(undefined); setEditing(undefined); setAdding(false); };
  const saved = (next: CalendarDay) => { if (selected) detail.reseed(); back(); if (!editing?.recurrence) setDay(next); feed.reseed(); };
  if ((adding || editing) && connection) return <EventEditor accountId={accountId} day={day} event={editing} query={connection.query}
    onBack={() => { setAdding(false); setEditing(undefined); }} onSaved={saved} />;
  if (selected) {
    const event = detail.snapshot.rows[0];
    return <div className="os-app-stack">
      <AutoRefresh resume={false} busy={detail.snapshot.state === "seeding"} onRefresh={detail.reseed} />
      {event ? <EventPage key={selected.occurrenceId} event={event} occurrence={feed.snapshot.rows.find(row => row.occurrenceId === selected.occurrenceId) ?? selected}
        query={connection?.query} accountId={accountId}
        canEdit={!detail.snapshot.error && detail.snapshot.state === "live" && (account ? account.canUpdate : holds("update", "data"))}
        canDelete={!detail.snapshot.error && detail.snapshot.state === "live" && (account ? account.canDelete : holds("update", "data"))}
        onBack={back} onEdit={() => setEditing(event)} onDeleted={() => { back(); feed.reseed(); }} /> : <>
        <Head title="Event" back={{ label: "Agenda", onSelect: back }} />
        <LiveList source={detail.source} rowId={row => row.id} fingerprint={row => row.startsAt} renderRow={() => null}
          label="Event" emptyText={account ? "This event is no longer on this calendar." : "This event is no longer on your calendar."} errorContent={<></>} />
      </>}
      {detail.snapshot.error && <Notice tone="warn" sentence="Could not read this event." detail={refusalSentence(detail.snapshot.error)}><Button onClick={detail.reseed}>Try again</Button></Notice>}
    </div>;
  }
  return <div className="os-app-stack os-calendar-app">
    <AutoRefresh resume={false} busy={feed.snapshot.state === "seeding" || feed.loadingMore} onRefresh={feed.reseed} />
    <Head title="Agenda" hideTitle>{picker}<Button onClick={() => { setDay(dayOf(new Date())); setCalendarReset(value => value + 1); }}>Today</Button>
      {owner && connection && (account ? account.canWrite : holds("create", "data")) && <AddButton outlined label="Add event" onClick={() => setAdding(true)} />}
    </Head>
    {notice}
    <div className="os-calendar-agenda">
      <CalendarMonth key={`${day.year}-${day.month}-${calendarReset}`} today={today} value={day} min={FIRST_DAY} max={LAST_DAY} label="Choose a day" onPick={setDay} />
      <section className="os-calendar-agenda-list" aria-label="Day agenda">
        <div className="os-calendar-day-heading"><h3>{dayLabel(day)}</h3><span className="os-caption">{browserZone()}</span></div>
        <LiveList source={view} label="Events" rowId={event => event.occurrenceId} fingerprint={event => JSON.stringify(event)}
          emptyContent={feed.hasMore ? <></> : <EmptyState icon={CalendarDays} title="No events">{`${account ? "This" : "Your"} calendar is clear ${compareDays(day, today) === 0 ? "today" : "on this day"}.`}</EmptyState>}
          errorContent={<></>} renderRow={event => {
            const unsupported = event.recurrenceStatus === "unsupported";
            const Icon = unsupported ? CircleHelp : event.recurrenceStatus === "expanded" ? Repeat2 : Clock;
            return <RecordRow icon={<Icon size={16} aria-hidden />} name={event.title}
              secondary={unsupported ? "Dates unavailable · Unsupported repeat rule" : eventTime(event)}
              trailing={event.location || undefined} onOpen={() => setSelected(event)} />;
          }} />
        <LoadMore feed={feed} />
        {feed.snapshot.error && <Notice tone="warn" sentence={account ? "Could not read this calendar." : "Could not read your calendar."} detail={refusalSentence(feed.snapshot.error)}><Button onClick={feed.reseed}>Try again</Button></Notice>}
      </section>
    </div>
  </div>;
}

function EventPage({ event, occurrence, query, accountId, canEdit, canDelete, onBack, onEdit, onDeleted }: {
  event: CalendarEvent; occurrence: CalendarOccurrence; query?: QueryClient; accountId?: string; canEdit: boolean; canDelete: boolean; onBack: () => void; onEdit: () => void; onDeleted: () => void;
}) {
  const [confirm, setConfirm] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [error, setError] = useState("");
  const { active, call } = useCallkeyLinkAPI();
  const generation = !accountId && event.source === "externalSync" ? /^callkey:[^:]+:([^:]+)$/.exec(event.externalRef)?.[1] : undefined;
  const [detached, setDetached] = useState("");
  useEffect(() => {
    let current = true;
    setDetached("");
    if (active && canDelete && generation) {
      call<{ links: CallkeyLink[] }>("links").then(({ links }) => {
        if (current && Array.isArray(links) && !links.some(link => link.id === generation)) setDetached(generation);
      }).catch(() => { /* An unknown link keeps the booking read-only. */ });
    }
    return () => { current = false; };
  }, [generation, active, canDelete, call]);
  const native = !!accountId || event.source === "native";
  const editable = canEdit && !!query && native;
  const removable = canDelete && !!query && (native || (!!generation && detached === generation));
  const series = !!event.recurrence;
  // Dates on the detail page refer to the selected occurrence. If the series
  // changed since that occurrence was computed, only the current seed is known.
  const stale = series && occurrence.createdAt !== event.createdAt;
  const unsupported = occurrence.recurrenceStatus === "unsupported";
  const seedDates = series && (stale || unsupported);
  const shown = series && !seedDates ? occurrence : event;
  async function remove() {
    if (!removable || !confirm || deleting) return false;
    setDeleting(true);
    setError("");
    try {
      if (accountId) await query!.deleteAccountCalendarEvent({ accountId, eventId: event.id });
      else await query!.deleteCalendarEvent({ eventId: event.id });
      onDeleted();
      return true;
    } catch (cause) {
      setError(refusalSentence(cause));
      setDeleting(false);
      return false;
    }
  }
  return <>
    <Head title={event.title} back={{ label: "Agenda", onSelect: onBack }}>{editable && <Button disabled={deleting} onClick={onEdit}>{series ? "Edit series" : "Edit event"}</Button>}</Head>
    {seedDates && <Notice tone="warn" sentence={stale ? "This series has changed. Return to the agenda for its current dates." : "Occurrence dates are unavailable for this repeat rule."} />}
    <Facts>
      <Fact label={seedDates ? "Series starts" : "Date"} value={dayLabel(dayOf(new Date(shown.startsAt)))} />
      <Fact label={seedDates ? "First event time" : "Time"} value={eventTime(shown)} />
      <Fact label="Time zone" value={browserZone()} />
      {event.location && <Fact label="Location" value={event.location} />}
      {event.notes && <Fact label="Notes" value={event.notes} />}
      {series && <Fact label="Repeat rule" value={event.recurrence} />}
      {event.source === "externalSync" && <Fact label="Source" value={generation && detached === generation ? "Unlinked Callkey" : event.externalRef.startsWith("callkey:") ? "Callkey · Manage this booking in Callkey" : "Synced calendar"} />}
    </Facts>
    {removable && (confirm ? <InPlaceAsk role="group" aria-label="Confirm deletion" className="os-calendar-acts">
      <span>{series ? "Remove every occurrence of this series?" : "Remove this event?"}</span>
      <Button disabled={deleting} onClick={() => setConfirm(false)}>{series ? "Keep series" : "Keep event"}</Button>
      <Button tone="danger" busy={deleting} onClick={remove}>Confirm deletion</Button>
    </InPlaceAsk> : <div><Button tone="danger" onClick={() => setConfirm(true)}>{series ? "Delete series" : "Delete event"}</Button></div>)}
    {error && <Notice tone="error" sentence="Could not delete this event." detail={error} />}
  </>;
}
