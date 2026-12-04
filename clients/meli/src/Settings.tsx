import { useState } from "react";
import { setAppearance, useAppearance, type Appearance } from "./appearance";
import type { CanvasView } from "./Canvas";
import { operationLabel, operationMode, operationPurpose, type DirectoryPageStep, type DirectorySearch } from "./catalog";
import { type Tool } from "./scene";
import type { Request } from "./data";
import { describeDraftChange, GeneratedUtility, type UtilityItem } from "./GeneratedUtility";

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
function appearanceName(value: Appearance) {
  return modes.find(mode => mode.value === value)!.name;
}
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

export const workspaceDestinations = new Map([
  ["workspace", { label: "Workspace settings", noun: "operations" }],
]);

function settingsDescription(items: readonly UtilityItem[]) {
  const categories = new Set(items.map(item => item.data.category));
  if (categories.has("Workspace") && categories.has("Appearance"))
    return "Appearance preferences and workspace configuration.";
  if (categories.has("Appearance")) return "Appearance preferences for this device.";
  if (categories.has("Workspace")) return "Configuration for your workspace.";
}

const operationSchema = {
  type: "array",
  items: {
    type: "object",
    properties: {
      name: { type: "string" },
      description: { type: "string" },
      category: { type: "string", enum: ["Read from cluster", "Make changes", "Plan with agent"] },
    },
  },
};

export function Settings({
  workGoalId,
  view,
  request,
  receiptId,
  dismiss,
  workspace,
  search,
  accessKey,
  register,
}: {
  view: CanvasView;
  workGoalId?: string;
  request: Request;
  receiptId: string;
  dismiss: (saved: boolean) => void;
  workspace?: {
    tools: Tool[];
    select: (tool: Tool) => void;
    startWork?: () => void;
  };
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
    const changed = value === current.preference ? undefined : value;
    if (view.position) view.position.appearanceDraft = changed;
    setDraft(changed);
  }
  function close(save: boolean) {
    if (save && draft !== undefined && draft !== current.preference)
      setAppearance(draft);
    choose(undefined);
    dismiss(save);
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
  if (workspace)
    items.push({
      id: "workspace",
      data: {
        name: "Workspace settings",
        description: "Open your workspace configuration.",
        category: "Workspace",
      },
      open: (origin) => search.openDestination?.("workspace", origin),
    });
  // Search a name first: “Dark” names one mode, even though the Light
  // description also mentions dark ink. Broader terms can match category or copy.
  const tools = (workspace?.tools.filter((tool) => tool.app === "settings") ?? []).sort(
    (a, b) => Number(b.kind === "query") - Number(a.kind === "query") ||
      operationLabel(a).localeCompare(operationLabel(b)),
  );
  const inWorkspace = !!workspace && search.destination === "workspace";
  const choices: UtilityItem[] = inWorkspace
    ? tools.map((tool) => ({
        id: tool.name,
        data: {
          name: operationLabel(tool),
          description: operationPurpose(tool) ?? "",
          category: operationMode(tool),
        },
        open: () => workspace.select(tool),
      }))
    : items;
  const named = choices.filter((item) => search.matches(String(item.data.name)));
  const matches = named.length
    ? named
    : choices.filter((item) =>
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
    tools.map((tool) => [tool.name, tool.kind, tool.subject, tool.collection, tool.directAction, operationLabel(tool), tool.description]).sort((a, b) => String(a[0]).localeCompare(String(b[0]))),
  ]);
  const pagination = search.pagination;
  return (
    <GeneratedUtility
      scope="settings"
      description={inWorkspace ? "Operations available for your workspace." : settingsDescription}
      directoryGoal={workGoalId}
      workGoalId={!inWorkspace && !search.clear ? workGoalId : undefined}
      sectionField="category"
      exclusiveGroup={inWorkspace ? undefined : "Appearance"}
      items={matches}
      pagination={
        pagination && {
          ...pagination,
          noun: inWorkspace ? "Workspace settings" : "Settings",
          filtered: !!search.clear,
          trail: { ...pagination.trail, authorityKey },
          register,
        }
      }
      schema={inWorkspace ? operationSchema : schema}
      request={request}
      receiptId={receiptId}
      controls={inWorkspace ? (search.clear ? { clearFilter: search.clear } : undefined) : {
        clearFilter: search.clear,
        draft: {
          changes: draft !== undefined && draft !== current.preference
            ? [describeDraftChange("Appearance", appearanceName(current.preference), appearanceName(draft))] : [],
          close,
        },
      }}
      view={{
        ...view,
        ...search.view,
        actions: [
          search.action,
          ...(inWorkspace && workspace.startWork ? [{ label: "Start work here", invoke: workspace.startWork }] : []),
        ],
        heading: "Settings",
        subtitle:
          search.status(matches.length) ??
          (inWorkspace
            ? tools.length ? "Choose a workspace operation." : "No workspace operations available."
            : "Manage settings for Meli."),
        trail: undefined,
        appearance: {
          night: preview.night,
          toggle: () => choose(preview.night ? "light" : "dark"),
        },
      }}
    />
  );
}
