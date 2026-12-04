import { useAppearance, setAppearance } from "./appearance";
import { Canvas, type CanvasView } from "./Canvas";

export function Settings({
  view,
  workspaceSettings,
}: {
  view: CanvasView;
  workspaceSettings?: () => void;
}) {
  const { preference } = useAppearance();
  return (
    <Canvas
      view={{
        ...view,
        heading: "Settings",
        entries: [
          { title: "Appearance", kind: "section" },
          ...(["system", "light", "dark"] as const).map((value) => ({
            title: { system: "Follow device", light: "Light", dark: "Dark" }[
              value
            ],
            detail: preference === value ? "Selected" : undefined,
            action: () => setAppearance(value),
          })),
          ...(workspaceSettings
            ? [{ title: "Workspace settings", action: workspaceSettings }]
            : []),
        ],
      }}
    />
  );
}
