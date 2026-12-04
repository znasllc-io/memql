import { useLayoutEffect, useRef, type PointerEvent } from "react";
import type { Plot } from "./hiveCamera";

const clamp = (value: number, max: number) => Math.min(max, Math.max(0, value));

// The native input supplies focus, pointer capture and assistive input. The
// WebGL compositor draws the track and previews a drag before it commits.
export function CanvasRange({
  box,
  label,
  active,
  max,
  vertical = false,
  inset,
  preview,
  setPreview,
  setFocus,
  onSelect,
  valueText,
  controls, live, arrowStep = 1, pageStep = 1,
}: {
  controls?: string;
  live?: boolean;
  arrowStep?: number;
  pageStep?: number;
  box: Plot;
  label: string;
  active: number;
  max: number;
  vertical?: boolean;
  inset: number;
  preview: number | null;
  setPreview: (index: number | null) => void;
  setFocus: (visible: boolean) => void;
  onSelect: (index: number) => void;
  valueText: (index: number) => string;
}) {
  const touch = useRef<number | null>(null);
  const index = clamp(preview ?? active, max);
  useLayoutEffect(() => {
    // A removed scrollbar may never receive blur. Its replacement starts unfocused.
    if (vertical) return () => setFocus(false);
  }, [vertical, setFocus]);
  function stopAt(e: PointerEvent<HTMLInputElement>) {
    const rect = e.currentTarget.getBoundingClientRect();
    const length = vertical ? rect.height : rect.width;
    const at = vertical ? e.clientY - rect.top : e.clientX - rect.left;
    return clamp(
      Math.round(((at - inset) / Math.max(1, length - 2 * inset)) * max),
      max,
    );
  }
  function select(next: number) {
    if (next !== active) onSelect(next);
  }
  function cancel() {
    touch.current = null;
    setPreview(null);
  }
  return (
    <input
      type="range"
      role={controls ? "scrollbar" : undefined}
      aria-controls={controls}
      aria-label={label}
      aria-orientation={vertical ? "vertical" : "horizontal"}
      aria-valuemin={0}
      aria-valuemax={max}
      aria-valuenow={index}
      aria-valuetext={valueText(index)}
      min={0}
      max={max}
      step={1}
      value={index}
      style={{
        position: "absolute",
        left: box.x,
        top: box.y,
        width: box.w,
        height: box.h,
        margin: 0,
        opacity: 0,
        cursor: "pointer",
        touchAction: "none",
      }}
      onFocus={(e) => setFocus(e.currentTarget.matches(":focus-visible"))}
      onBlur={() => {
        cancel();
        setFocus(false);
      }}
      onPointerDown={(e) => {
        if (e.button !== 0 || touch.current !== null) return;
        e.preventDefault();
        touch.current = e.pointerId;
        e.currentTarget.focus({ preventScroll: true });
        e.currentTarget.setPointerCapture(e.pointerId);
        setFocus(false);
        if (live) select(stopAt(e));
        else setPreview(stopAt(e));
      }}
      onPointerMove={(e) => {
        if (touch.current !== e.pointerId) return;
        if (live) select(stopAt(e));
        else setPreview(stopAt(e));
      }}
      onPointerUp={(e) => {
        if (touch.current !== e.pointerId) return;
        const next = stopAt(e);
        cancel();
        select(next);
      }}
      onPointerCancel={cancel}
      onLostPointerCapture={cancel}
      onKeyDown={(e) => {
        if (e.altKey || e.ctrlKey || e.metaKey) return;
        const next = {
          ArrowRight: index + arrowStep,
          ArrowUp: index + (vertical ? -arrowStep : arrowStep),
          End: max,
          ArrowLeft: index - arrowStep,
          ArrowDown: index + (vertical ? arrowStep : -arrowStep),
          ...(vertical ? { PageDown: index + pageStep, PageUp: index - pageStep } : {}),
          Home: 0,
        }[e.key];
        if (next === undefined) return;
        e.preventDefault();
        e.stopPropagation();
        cancel();
        setFocus(true);
        select(clamp(next, max));
      }}
      onChange={(e) => {
        if (touch.current === null) select(e.currentTarget.valueAsNumber);
      }}
    />
  );
}
