import { describe, expect, it } from "vitest";
import { checkedScene, contentOf, type Scene } from "../src/scene";
import { choiceLayout, revise } from "../src/visualFeedback";

const settings = contentOf([
  { name: "Follow device", category: "Appearance" },
  { name: "Workspace settings", category: "Workspace" },
]);
const current: Scene = {
  version: 1,
  kind: "collection",
  fields: settings.fields,
  accent: "blue",
  parts: [{ type: "summary", fields: settings.fields }],
};
const regenerate = (note: string, rejected: Scene[] = []) =>
  revise("regenerate", note, current, settings, rejected, true, {
    deck: true,
    viewLabel: "Settings",
  });

describe("delegating layout choice to Meli", () => {
  it.each([
    "just select a different view for settings please",
    "Can you pick another layout for me?",
    "Could you show me something different?",
    "Try something else",
    "You decide",
    "Choose for me",
    "Please",
  ])("chooses an applicable alternative for %s", (note) => {
    const { replacement } = regenerate(note);
    expect(checkedScene(replacement, settings.fields)).toEqual(replacement);
    expect(choiceLayout(replacement!)).toBe("stack");
    expect(replacement?.accent).toBe(current.accent);
  });

  it("honors additional instructions and avoids disliked alternatives", () => {
    const first = regenerate("another view").replacement!;
    const next = regenerate("another view", [first]).replacement!;
    expect(next).toBeDefined();
    expect(next).not.toEqual(first);
    expect(next).not.toEqual(current);
    expect(regenerate("another layout with compact rows").replacement?.layout?.rowDensity).toBe("compact");
    expect(regenerate("another layout with red text").problem).toMatch(/palette/);
  });

  it("uses an alternative that fits the scene when all eight sections are occupied", () => {
    const full: Scene = {
      ...current,
      parts: Array.from({ length: 8 }, () => ({ type: "status", fields: settings.fields })),
    };
    const next = revise("regenerate", "try another view", full, settings, [], true).replacement;
    expect(next).toBeDefined();
    expect(checkedScene(next, settings.fields)).toEqual(next);
  });

  it("keeps a named request in the current view", () => {
    expect(regenerate("choose another view for the settings").replacement).toBeDefined();
    expect(regenerate("choose another view for payroll").replacement).toBeUndefined();
    expect(regenerate("choose a different app").replacement).toBeUndefined();
  });
});
