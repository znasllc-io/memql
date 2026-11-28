import { useEffect } from "react";
import { useOs } from "../../chrome/state";
import { appById, canOpen, sectionsFor } from "../../system/registry";
import { takeCalendarSettings } from "./openCalendar";

export function CalendarOpenDispatcher() {
  const { actions, registry, accessEpoch } = useOs();
  useEffect(() => {
    const app = appById(registry, "calendar");
    if (app && canOpen(registry, app.id) && sectionsFor(app).some(s => s.id === "settings") && takeCalendarSettings()) {
      actions.openApp(app.id, "settings");
    }
  }, [actions, registry, accessEpoch]);
  return null;
}
