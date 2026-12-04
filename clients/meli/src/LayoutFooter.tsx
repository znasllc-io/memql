import { useId, useRef, type CSSProperties, type KeyboardEvent } from "react";
import type { Action } from "./Canvas";
import type { Plot } from "./hiveCamera";
import { feedbackGlyphPaths, type FeedbackFooterLayout } from "./workFeedback";

export const layoutFooterDuration = 200;
const rect = (box: Plot): CSSProperties => ({
  left: box.x, top: box.y, width: box.w, height: box.h,
});

interface Props {
  left: number;
  bottom: number;
  width: number;
  layout: FeedbackFooterLayout;
  expandedLayout: FeedbackFooterLayout;
  actions: Action[];
  open: boolean;
  moving: boolean;
  toggle: () => void;
}

export function LayoutFooter({left, bottom, width, layout, expandedLayout, actions, open, moving, toggle}: Props) {
  const id = useId();
  const pill = layout.pill!;
  const trigger = layout.options[0]!;
  const strip = useRef<HTMLDivElement>(null);
  const stripWidth = expandedLayout.scrollable ? expandedLayout.pill!.w - trigger.w : 0;
  function moveThroughStrip(event: KeyboardEvent<HTMLDivElement>) {
    if (!stripWidth || event.altKey || event.ctrlKey || event.metaKey) return;
    const buttons = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>("button:enabled"));
    const at = buttons.indexOf(event.target as HTMLButtonElement);
    const last = buttons.length - 1;
    const next = {ArrowLeft: Math.max(0, at - 1), ArrowRight: Math.min(last, at + 1), Home: 0, End: last}[event.key];
    if (at < 0 || next === undefined) return;
    event.preventDefault();
    buttons[next]?.focus({preventScroll: true});
  }
  const inPill = (box: Plot, inset = 0) => rect({...box, x: box.x - pill.x - inset, y: box.y - pill.y});
  return (
    <div className="layout-footer" data-moving={moving || undefined} style={{left, top: bottom - layout.height, width,
      height: layout.height, "--footer-motion-duration": layoutFooterDuration + "ms"} as CSSProperties}>
      <div className="layout-options-pill" style={rect(pill)}>
        <button type="button" data-feedback-disclosure aria-label="Layout feedback options"
          aria-expanded={open} aria-controls={id} onClick={() => {
            if (!open && strip.current) strip.current.scrollLeft = 0;
            toggle();
          }} style={inPill(trigger)}>
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <g className="layout-options-dots" fill="currentColor">
              <circle cx="5.5" cy="12" r="1.8"/><circle cx="12" cy="12" r="1.8"/><circle cx="18.5" cy="12" r="1.8"/>
            </g>
            <path className="layout-options-close" d="m14.8 6-6 6 6 6" />
          </svg>
        </button>
        <div id={id} ref={strip} role="group" aria-label="View feedback" inert={!open} aria-hidden={!open}
          className={stripWidth ? "layout-options-strip" : undefined}
          style={stripWidth ? {left: trigger.w, top: 0, width: stripWidth, height: trigger.h} : undefined}
          onKeyDown={moveThroughStrip} onFocusCapture={event => {
            const item = event.target;
            if (!stripWidth || !(item instanceof HTMLButtonElement)) return;
            const viewport = event.currentTarget;
            if (item.offsetLeft < viewport.scrollLeft) viewport.scrollLeft = item.offsetLeft;
            else if (item.offsetLeft + item.offsetWidth > viewport.scrollLeft + viewport.clientWidth)
              viewport.scrollLeft = item.offsetLeft + item.offsetWidth - viewport.clientWidth;
          }}>
          {actions.map((action, i) => (
            <button key={action.glyph ?? action.label} type="button" data-visual-action
              aria-label={action.label} aria-pressed={action.pressed} aria-description={action.description}
              disabled={!open || action.disabled} onClick={() => action.invoke()} style={inPill(expandedLayout.options[i + 1]!, stripWidth ? trigger.w : 0)}>
              <svg viewBox="0 0 24 24" aria-hidden="true">
                <path d={feedbackGlyphPaths[action.glyph ?? ""]} fill={action.pressed ? "currentColor" : "none"} />
              </svg>
            </button>
          ))}
        </div>
      </div>
      {!!layout.buttons.length && (
        <div role="group" aria-label="Work controls">
          {layout.dividers.map((dot, i) => <span key={i} className="layout-footer-dot" aria-hidden="true"
            style={{left: dot.x - 2, top: dot.y - 2}} />)}
          {layout.buttons.map(({action, ...box}) => (
            <button key={action.glyph ?? action.label} type="button" className="layout-work-action"
              data-emphasis={action.emphasis} aria-label={action.label} aria-description={action.description}
              aria-pressed={action.pressed} disabled={action.disabled} onClick={() => action.invoke()} style={rect(box)}>
              <span>{action.label}</span>
              {action.detailLabel && <><i aria-hidden="true" /><span>{action.detailLabel}</span></>}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
