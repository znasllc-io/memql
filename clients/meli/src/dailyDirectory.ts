import type { Request } from "./data";
import type { DirectorySearchGroup, Place } from "./navigation";
import { InputHint } from "./problems";
import { record } from "./scene";

export type DirectorySurface = "settings" | "apps";
export type DirectoryPlace = Extract<Place, { type: DirectorySurface }>;
type DirectoryRail = { groups: DirectorySearchGroup[]; active: number };

const changedElsewhere = "This session changed on another device. Reopen it to load the latest groups.";

interface Visit {
  surface: DirectorySurface;
  version: number;
  writing?: Promise<void>;
  conflicted?: boolean;
}

function restoredGroups(value: unknown): DirectoryRail | undefined {
  if (value == null) return;
  if (!record(value) || !Array.isArray(value.groups) || !value.groups.length ||
      !Number.isInteger(value.active) || Number(value.active) < 0 || Number(value.active) >= value.groups.length ||
      !value.groups.every(g => record(g) && typeof g.query === "string" && Number.isSafeInteger(g.start)))
    throw Error("Invalid saved directory rail");
  return { groups: value.groups as DirectorySearchGroup[], active: Number(value.active) };
}

// Each instance belongs to the current verified account. The server owns the date
// boundary and work identity, including across reloads and other signed-in devices.
export class DailyDirectories {
  private visits = new Map<string, Visit>();
  constructor(private request: Request) {}

  async open(surface: DirectorySurface, goalId?: string) {
    // A quick exit and re-entry must see the last page the user selected.
    await Promise.allSettled([...this.visits.values()].filter(v => v.surface === surface).map(v => v.writing));
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
    const data = await this.request(`/meli/${surface}/work`, "POST", { tz, goalId });
    if (!record(data) || typeof data.goalId !== "string" || !data.goalId ||
        (goalId && goalId !== data.goalId) || typeof data.conversationId !== "string" ||
        !data.conversationId || !Number.isSafeInteger(data.railVersion))
      throw Error("Invalid daily session");
    const searches = restoredGroups(data.rail);
    const previous = this.visits.get(data.goalId);
    const version = Number(data.railVersion);
    const refreshed = previous !== undefined && (previous.conflicted === true || previous.version !== version);
    this.visits.set(data.goalId, { surface, version });
    const selected = searches?.groups[searches.active];
    const directory: DirectoryPlace = {
      type: surface, goalId: data.goalId, receiptId: data.conversationId,
      ...(selected && { searches, search: selected.query, start: selected.start, limit: selected.limit, origin: selected.origin }),
    };
    return { directory, refreshed };
  }

  async save(place: DirectoryPlace) {
    const goalId = place.goalId;
    const visit = goalId && this.visits.get(goalId);
    if (!visit || visit.surface !== place.type || !place.searches) return;
    const { groups, active } = place.searches;
    const write = async () => {
      if (visit.conflicted)
        throw new InputHint(changedElsewhere);
      try {
        const result = await this.request(`/meli/${place.type}/work/${encodeURIComponent(goalId)}/rail`, "PUT",
          { rail: { groups, active }, railVersion: visit.version });
        if (!record(result) || !Number.isSafeInteger(result.railVersion)) throw Error("Invalid rail revision");
        visit.version = Number(result.railVersion);
      } catch (error) {
        if ((error as { status?: number } | null)?.status === 409) {
          visit.conflicted = true;
          throw new InputHint(changedElsewhere);
        }
        throw error;
      }
    };
    // Serialize updates per work ID, including a second click while the first is in flight.
    const pending = (visit.writing ?? Promise.resolve()).then(write, write);
    visit.writing = pending;
    try { await pending; }
    finally { if (visit.writing === pending) visit.writing = undefined; }
  }
}
