import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { LayoutFooter } from "../src/LayoutFooter";
import { layoutFeedbackFooter } from "../src/workFeedback";

afterEach(cleanup);

it("reveals the final option by keyboard while the disclosure and commit actions stay available", () => {
  const ctx = { save() {}, restore() {}, measureText: (text: string) => ({width: 7 * text.length}) } as CanvasRenderingContext2D;
  const controls = [
    {label: "Cancel", emphasis: "secondary" as const, invoke: vi.fn()},
    {label: "Save", emphasis: "primary" as const, invoke: vi.fn()},
  ];
  const actions = ["bookmark", "like", "dislike", "regenerate", "history"].map(glyph => ({
    glyph, label: glyph, invoke: vi.fn(),
  }));
  const width = 239;
  const expanded = layoutFeedbackFooter(ctx, controls, width, 6, true, true);
  const collapsed = layoutFeedbackFooter(ctx, controls, width, 1, true, true);
  const widget = (open: boolean) => (
    <LayoutFooter left={19} bottom={198} width={width} actions={actions}
      layout={open ? expanded : collapsed} expandedLayout={expanded} open={open} moving={false} toggle={() => {}} />
  );
  const mounted = render(widget(true));
  const strip = screen.getByRole("group", {name: "View feedback"});
  const options = within(strip).getAllByRole("button");
  // jsdom has no layout engine. Supply the metrics a real browser reads
  // from the actual 44px buttons and their measured strip viewport.
  const widthInView = expanded.pill!.w - 44;
  Object.defineProperty(strip, "clientWidth", {value: widthInView});
  options.forEach((option, i) => {
    Object.defineProperty(option, "offsetLeft", {value: i * 44});
    Object.defineProperty(option, "offsetWidth", {value: 44});
  });
  options[0]!.focus();
  fireEvent.keyDown(options[0]!, {key: "End"});
  expect(document.activeElement).toBe(options[4]);
  expect(strip.scrollLeft).toBe(220 - widthInView);
  fireEvent.click(options[4]!);
  expect(actions[4]!.invoke).toHaveBeenCalledOnce();
  fireEvent.keyDown(options[4]!, {key: "Home"});
  expect(document.activeElement).toBe(options[0]);
  expect(strip.scrollLeft).toBe(0);
  const trigger = screen.getByRole("button", {name: "Layout feedback options"});
  const save = screen.getByRole("button", {name: "Save"});
  fireEvent.click(save);
  expect(controls[1]!.invoke).toHaveBeenCalledOnce();
  mounted.rerender(widget(false));
  expect(screen.queryByRole("button", {name: "history"})).toBeNull();
  expect(screen.getByRole("button", {name: "Layout feedback options"})).toBe(trigger);
  expect(screen.getByRole("button", {name: "Save"})).toBe(save);
});
