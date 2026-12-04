import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { ChoiceDeck } from "../src/choiceDeck";
import { conversationMessages } from "../src/conversationLayout";
import { compose, contentOf } from "../src/scene";
import { useGeneratedScene } from "../src/useGeneratedScene";
import { VisualHistory } from "../src/visualHistory";

const deck: ChoiceDeck = {noun: "Settings", choices: {layout: "stack", items: []}, controls: [], start: 0, selectStart: vi.fn()};
const changes = ["Appearance would change from Follow device to Dark.", "App selection would change from None to Fleet."];

it("opens a local review on an empty filtered view and revokes its controls after editing, navigation or a changed draft", () => {
  const request = vi.fn(async () => ({}));
  const close = vi.fn();
  const model = contentOf([], {});
  const {result, rerender} = renderHook(({authorityKey, changes}) =>
    useGeneratedScene(request, "test", {}, model, {
      authorityKey, enabled: false, discardReview: {changes, close},
    }), {initialProps: {authorityKey: "a", changes}});
  const frame = () => result.current.withHistory(deck);
  const open = () => {
    act(() => result.current.requestDiscard());
    return frame();
  };
  const first = open();
  expect(first.trail!.groups).toHaveLength(2);
  expect(first.trail!.transition).toMatchObject({from: "original", to: first.sourceKey, direction: "forward"});
  expect(conversationMessages(first.conversation!)).toEqual([{speaker: "Meli", text: expect.stringContaining(changes.join("\n"))}]);
  expect(first.conversation!.announcement).toContain(changes.join("\n"));
  expect(first.controls.map(a => [a.label, a.emphasis, a.separatorBefore])).toEqual([
    ["Discard changes", undefined, undefined],
    ["Keep editing", "secondary", false],
    ["Save changes", "primary", true],
  ]);
  expect(result.current.layoutVersions).toEqual([]);
  act(() => first.controls[1]!.invoke());
  expect(frame().trail!.groups).toHaveLength(1);
  expect(frame().trail!.transition).toMatchObject({from: first.sourceKey, to: "original", direction: "backward"});

  const moved = open();
  expect(moved.sourceKey).toBe(first.sourceKey);
  expect(moved.conversation!.submission).not.toBe(first.conversation!.submission);
  act(() => moved.trail!.groups[0]!.open());
  const changed = open();
  rerender({authorityKey: "a", changes: ["Appearance would change from Follow device to Light."]});
  expect(frame().conversation).toBeUndefined();
  const otherAccount = open();
  rerender({authorityKey: "b", changes});
  expect(frame().conversation).toBeUndefined();
  act(() => [first, moved, changed, otherAccount].forEach(frame => {
    frame.controls[0]!.invoke();
    frame.controls[2]!.invoke();
  }));
  expect(close).not.toHaveBeenCalled();

  const current = open();
  act(() => {
    current.controls[2]!.invoke();
    current.controls[2]!.invoke();
    current.controls[0]!.invoke();
  });
  expect(close).toHaveBeenCalledExactlyOnceWith(true);
  expect(request).not.toHaveBeenCalled();
});

it("shares an open proposal's transcript and preserves the original proposal when the local decision ends", () => {
  const history = new VisualHistory();
  const scene = compose(contentOf([{name: "Appearance"}], {}), [])!;
  history.restore("settings", "shape", scene, [{id: "request", previous: scene, instruction: "Use cards", eligible: true}]);
  const frame = () => history.deck(deck, "settings", "auth", vi.fn(), []);
  const proposal = frame().trail!.groups[1]!.id;
  const versions = history.versions("settings");
  expect(history.beginDiscardReview("settings", changes, 0)).toBe(true);
  const review = history.discardReview("settings")!;
  const reviewing = frame();
  expect(reviewing.trail!.groups).toHaveLength(2);
  expect(reviewing.sourceKey).toBe(proposal);
  expect(conversationMessages(reviewing.conversation!)).toEqual([
    {speaker: "You", text: "Use cards"}, {speaker: "Meli", text: expect.stringContaining(changes[0]!)},
  ]);
  expect(history.endDiscardReview(review, 0)).toBe(true);
  frame().trail!.groups[1]!.open();
  const revision = history.conversation("settings")!;
  expect(conversationMessages(frame().conversation!)).toEqual([{speaker: "You", text: "Use cards"}]);
  expect(history.versions("settings")).toEqual(versions);
  expect(history.confirm("settings", revision)).toBe(true);
  history.complete("settings", revision, scene);
  history.beginDiscardReview("settings", changes, 0);
  expect(frame().trail!.groups.map(g => g.label)).toEqual(["Settings", "Layout request", "Unsaved changes"]);
});
