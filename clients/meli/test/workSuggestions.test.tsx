import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { webcrypto } from "node:crypto";
import {
  SuggestedWork,
  suggestionRequestId,
  useWorkSuggestions,
} from "../src/Suggestions";
import type { CanvasView } from "../src/Canvas";

vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => (
    <section>
      <h1>{view.heading}</h1>
      <p>{view.subtitle}</p>
      {view.entries?.map((e) => (
        <button key={e.title} onClick={e.action}>
          {e.title}
        </button>
      ))}
      {view.actions?.map((a) => (
        <button key={a.label} disabled={a.disabled} onClick={a.invoke}>
          {a.label}
        </button>
      ))}
    </section>
  ),
}));

const suggestion = {
  id: "abc",
  title: "Review release logs",
  reason: "From your release session.",
  prompt: "Review the release logs tomorrow.",
};
const feed = {
  enabled: true,
  nextCheckAt: new Date(Date.now() + 1800000).toISOString(),
  suggestions: [suggestion],
};
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("loads on entry and leaves proposed work for the user to choose", async () => {
  const request = vi.fn().mockResolvedValue(feed);
  const { result, rerender } = renderHook(
    ({ active }) => useWorkSuggestions(request, active),
    { initialProps: { active: false } },
  );
  expect(request).not.toHaveBeenCalled();
  rerender({ active: true });
  await waitFor(() => expect(result.current.feed).toEqual(feed));
  const start = vi.fn().mockResolvedValue(undefined),
    schedule = vi.fn();
  render(
    <SuggestedWork
      view={{ key: "work", heading: "" }}
      selection="abc"
      store={result.current}
      open={vi.fn()}
      start={start}
      schedule={schedule}
      canWork
    />,
  );
  expect(screen.getByText(suggestion.reason)).toBeTruthy();
  expect(start).not.toHaveBeenCalled();
  expect(schedule).not.toHaveBeenCalled();
  expect(request).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole("button", { name: "Schedule" }));
  expect(schedule).toHaveBeenCalledWith(suggestion);
  expect(start).not.toHaveBeenCalled();
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Work now" }));
  });
  expect(start).toHaveBeenCalledOnce();
});

it("persists explicit dismissal and refreshes preferences across visits", async () => {
  const paused = { ...feed, suggestions: [], enabled: false };
  const request = vi
    .fn()
    .mockResolvedValueOnce(feed)
    .mockResolvedValueOnce(null)
    .mockResolvedValueOnce(null)
    .mockResolvedValueOnce(paused);
  const { result } = renderHook(() => useWorkSuggestions(request, true));
  await waitFor(() => expect(result.current.feed?.suggestions).toHaveLength(1));
  await act(async () => {
    await result.current.update("abc", "dismiss");
  });
  expect(request).toHaveBeenCalledWith(
    "/meli/suggestions/abc/dismiss",
    "POST",
    undefined,
  );
  expect(result.current.feed?.suggestions).toHaveLength(0);
  await act(async () => {
    await result.current.update("", "preferences", false);
  });
  expect(request).toHaveBeenCalledWith(
    "/meli/suggestions/preferences",
    "PATCH",
    { enabled: false },
  );
  await waitFor(() => expect(result.current.feed).toEqual(paused));
});

it("keeps the same request ID on retry and distinguishes different suggestions", async () => {
  vi.stubGlobal("crypto", webcrypto);
  const id = await suggestionRequestId("rule-one");
  expect(id).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  expect(await suggestionRequestId("rule-one")).toBe(id);
  expect(await suggestionRequestId("rule-two")).not.toBe(id);
});
