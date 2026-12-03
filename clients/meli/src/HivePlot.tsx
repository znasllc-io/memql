import { useLayoutEffect, useRef, type PointerEvent } from "react";
import { type HiveCamera, type Plot, type Point } from "./hiveCamera";

type Contact = { origin: Point; at: Point; pan: boolean };
const span = (a: Point, b: Point) => Math.hypot(a.x - b.x, a.y - b.y);
const midpoint = (a: Point, b: Point) => ({
  x: (a.x + b.x) / 2,
  y: (a.y + b.y) / 2,
});

export function HivePlot({
  plot,
  camera,
  pan,
  pick,
  clear,
  open,
}: {
  plot: Plot;
  camera: HiveCamera;
  pan: boolean;
  pick: (p: Point) => boolean;
  clear: () => void;
  open: (p: Point) => void;
}) {
  const node = useRef<HTMLDivElement>(null),
    contacts = useRef(new Map<number, Contact>());
  const dragged = useRef(false);
  function at(e: PointerEvent<HTMLDivElement>): Point {
    const bounds = e.currentTarget.getBoundingClientRect();
    return {
      x: plot.x + e.clientX - bounds.left,
      y: plot.y + e.clientY - bounds.top,
    };
  }
  useLayoutEffect(() => {
    const el = node.current!;
    const wheel = (e: WheelEvent) => {
      e.preventDefault();
      e.stopPropagation();
      clear();
      const bounds = el.getBoundingClientRect();
      const factor =
        e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? bounds.height : 1;
      if (e.shiftKey && !e.ctrlKey) {
        camera.pan(
          -(e.deltaX || e.deltaY) * factor,
          e.deltaX ? -e.deltaY * factor : 0,
        );
      } else {
        camera.zoom(
          Math.exp(
            -Math.max(-700, Math.min(700, e.deltaY * factor)) *
              (e.ctrlKey ? 0.012 : 0.0025),
          ),
          {
            x: plot.x + e.clientX - bounds.left,
            y: plot.y + e.clientY - bounds.top,
          },
        );
      }
    };
    // Safari trackpads send gesture events for a pinch. Touchscreens are
    // handled from the two actual contact positions below.
    let previousScale = 1;
    const safariPinch = (event: Event) => {
      event.preventDefault();
      if (contacts.current.size) return;
      clear();
      const { scale, clientX, clientY } = event as Event & {
        scale: number;
        clientX: number;
        clientY: number;
      };
      if (event.type === "gesturestart") {
        previousScale = scale || 1;
        return;
      }
      if (scale > 0 && previousScale > 0) {
        const r = el.getBoundingClientRect();
        camera.zoom(
          scale / previousScale,
          Number.isFinite(clientX) && Number.isFinite(clientY)
            ? { x: plot.x + clientX - r.left, y: plot.y + clientY - r.top }
            : undefined,
        );
        previousScale = scale;
      }
    };
    el.addEventListener("wheel", wheel, { passive: false });
    el.addEventListener("gesturestart", safariPinch, { passive: false });
    el.addEventListener("gesturechange", safariPinch, { passive: false });
    return () => {
      el.removeEventListener("wheel", wheel);
      el.removeEventListener("gesturestart", safariPinch);
      el.removeEventListener("gesturechange", safariPinch);
    };
  }, [camera, plot, clear]);
  const end = (e: PointerEvent<HTMLDivElement>, cancel: boolean) => {
    const contactsNow = contacts.current,
      touch = contactsNow.get(e.pointerId);
    if (!touch) return;
    const point = at(e);
    if (
      !cancel &&
      e.button === 0 &&
      !dragged.current &&
      span(point, touch.origin) < 6
    )
      open(point);
    contactsNow.delete(e.pointerId);
    if (!contactsNow.size) {
      const hover =
        !cancel &&
        e.pointerType === "mouse" &&
        point.x >= plot.x &&
        point.x <= plot.x + plot.w &&
        point.y >= plot.y &&
        point.y <= plot.y + plot.h;
      if (!hover) clear();
      dragged.current = false;
      e.currentTarget.style.cursor = hover && pick(point) ? "pointer" : "grab";
    }
  };
  return (
    <div
      className="hive-plot"
      ref={node}
      role="group"
      tabIndex={0}
      aria-label="3D Hive camera"
      aria-description="Drag to orbit. Shift-drag or use two fingers to pan. Scroll or pinch to zoom. Use arrow keys to orbit, Shift and arrows to pan, plus and minus to zoom, and Home to fit the Hive."
      style={{ left: plot.x, top: plot.y, width: plot.w, height: plot.h }}
      onBlur={(e) => {
        delete e.currentTarget.dataset.pointerFocus;
        clear();
      }}
      onPointerLeave={clear}
      onContextMenu={(e) => e.preventDefault()}
      onPointerDown={(e) => {
        if (e.button < 0 || e.button > 2) return;
        e.preventDefault();
        e.currentTarget.dataset.pointerFocus = "true";
        e.currentTarget.focus({ preventScroll: true });
        const point = at(e),
          points = contacts.current;
        if (!points.size) dragged.current = false;
        points.set(e.pointerId, {
          origin: point,
          at: point,
          pan: pan || e.shiftKey || e.button !== 0,
        });
        if (points.size > 1) {
          dragged.current = true;
          clear();
        } else if (e.pointerType === "touch") pick(point);
        e.currentTarget.setPointerCapture(e.pointerId);
      }}
      onPointerMove={(e) => {
        const points = contacts.current,
          contact = points.get(e.pointerId),
          next = at(e);
        if (!contact) {
          if (!points.size && e.pointerType !== "touch")
            e.currentTarget.style.cursor = pick(next) ? "pointer" : "grab";
          return;
        }
        if (!dragged.current && span(next, contact.origin) < 6) return;
        if (!dragged.current) clear();
        dragged.current = true;
        e.currentTarget.style.cursor = "grabbing";
        const old = contact.at;
        contact.at = next;
        if (points.size === 1) {
          if (contact.pan || e.shiftKey)
            camera.pan(next.x - old.x, next.y - old.y);
          else camera.orbit(next.x - old.x, next.y - old.y);
        } else if (points.size === 2) {
          const other = [...points.values()].find((v) => v !== contact)!.at;
          const before = span(other, old),
            after = span(other, next);
          if (before > 1 && after > 1)
            camera.zoom(
              after / before,
              midpoint(other, old),
              midpoint(other, next),
            );
        }
      }}
      onPointerUp={(e) => end(e, false)}
      onPointerCancel={(e) => end(e, true)}
      onLostPointerCapture={(e) => end(e, true)}
      onKeyDown={(e) => {
        delete e.currentTarget.dataset.pointerFocus;
        if (e.metaKey || e.ctrlKey || e.altKey) return;
        const step = 26;
        const delta = {
          ArrowLeft: [-step, 0],
          ArrowRight: [step, 0],
          ArrowDown: [0, step],
          ArrowUp: [0, -step],
        }[e.key];
        if (delta) {
          if (e.shiftKey || pan) camera.pan(delta[0]!, delta[1]!);
          else camera.orbit(delta[0]!, delta[1]!);
        } else if (e.key === "+" || e.key === "=") camera.zoom(1.25);
        else if (e.key === "-" || e.key === "_") camera.zoom(0.8);
        else if (e.key === "Home" || e.key === "0") camera.reset();
        else return;
        clear();
        e.preventDefault();
        e.stopPropagation();
      }}
    />
  );
}
