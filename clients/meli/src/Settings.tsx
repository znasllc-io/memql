import { useState } from "react";
import { setAppearance, useAppearance, type Appearance } from "./appearance";
import type { CanvasView } from "./Canvas";
import type { DirectoryPageStep, DirectorySearch } from "./catalog";
import type { Request } from "./data";
import { GeneratedUtility, type UtilityItem } from "./GeneratedUtility";

const modes: {
  value: Appearance;
  name: string;
  description: string;
  icon: UtilityItem["icon"];
}[] = [
  {
    value: "system",
    icon: "device",
    name: "Follow device",
    description: "Match your device’s appearance.",
  },
  {
    value: "light",
    icon: "sun",
    name: "Light",
    description: "Dark ink on warm paper.",
  },
  {
    value: "dark",
    icon: "moon",
    name: "Dark",
    description: "Light ink on a dark canvas.",
  },
];
const schema = {
  type: "array",
  items: {
    type: "object",
    properties: {
      name: { type: "string" },
      description: { type: "string" },
      category: { type: "string", enum: ["Appearance", "Workspace"] },
    },
  },
};

export function Settings({
  view,
  request,
  receiptId,
  dismiss,
  workspaceSettings,
  search,
  accessKey,
  register,
}: {
  view: CanvasView;
  request: Request;
  receiptId: string;
  dismiss: () => void;
  workspaceSettings?: () => void;
  search: DirectorySearch;
  accessKey: string;
  register: (step: DirectoryPageStep | null) => void;
}) {
  const current = useAppearance();
  const [draft, setDraft] = useState<Appearance | undefined>(
    view.position?.appearanceDraft,
  );
  const preview = useAppearance(draft);
  function choose(value?: Appearance) {
    if (view.position) view.position.appearanceDraft = value;
    setDraft(value);
  }
  function close(save: boolean) {
    if (save && draft !== undefined && draft !== current.preference)
      setAppearance(draft);
    choose(undefined);
    dismiss();
  }
  const items: UtilityItem[] = modes.map(
    ({ value, name, description, icon }) => ({
      id: value,
      icon,
      data: { name, description, category: "Appearance" },
      selected: preview.preference === value,
      open: () => choose(value),
    }),
  );
  if (workspaceSettings)
    items.push({
      id: "workspace",
      data: {
        name: "Workspace settings",
        description: "Open your workspace configuration.",
        category: "Workspace",
      },
      open: workspaceSettings,
    });
  // Search a name first: “Dark” names one mode, even though the Light
  // description also mentions dark ink. Broader terms can match category or copy.
  const named = items.filter((item) => search.matches(String(item.data.name)));
  const matches = named.length
    ? named
    : items.filter((item) =>
        search.matches(
          String(item.data.description),
          String(item.data.category),
        ),
      );
  // Every group rebuilds its rows from these currently authorized options.
  // Neither the active search nor an unsaved appearance changes its authority.
  const authorityKey = JSON.stringify([
    accessKey,
    items.map((item) => item.id),
  ]);
  const pagination = search.pagination;
  return (
    <GeneratedUtility
      scope="settings"
      sectionField="category"
      exclusiveGroup="Appearance"
      items={matches}
      pagination={
        pagination && {
          ...pagination,
          noun: "Settings",
          filtered: !!search.clear,
          trail: { ...pagination.trail, authorityKey },
          register,
        }
      }
      schema={schema}
      request={request}
      receiptId={receiptId}
      controls={{
        clearFilter: search.clear,
        save: {
          label: "Save",
          disabled: draft === undefined || draft === current.preference,
          invoke: () => close(true),
        },
        cancel: { label: "Cancel", invoke: () => close(false) },
      }}
      view={{
        ...view,
        ...search.view,
        actions: [search.action],
        heading: "Settings",
        subtitle:
          search.status(matches.length) ??
          "Choose an appearance for this device.",
        back: undefined,
        trail: undefined,
        appearance: {
          night: preview.night,
          toggle: () => choose(preview.night ? "light" : "dark"),
        },
      }}
    />
  );
}
