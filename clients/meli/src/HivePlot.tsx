import { useLayoutEffect, useRef, type PointerEvent } from "react";
import { type HiveCamera, type Plot, type Point } from "./hiveCamera";
import { cameraToolbar } from "./hiveCameraTools";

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
  toolsVisible,
  showTools,
  focusTool,
  togglePan,
}: {
  plot: Plot;
  camera: HiveCamera;
  pan: boolean;
  pick: (p: Point) => boolean;
  clear: () => void;
  open: (p: Point) => boolean | void;
  toolsVisible: boolean;
  showTools: (visible: boolean) => void;
  focusTool: (label: string) => void;
  togglePan: () => void;
}) {
  const node = useRef<HTMLDivElement>(null),
    contacts = useRef(new Map<number, Contact>());
  const dragged = useRef(false);
  const hovering = useRef(false),
    keyboard = useRef(false);
  const dismissTimer = useRef<number | undefined>(undefined);
  const toolbar = toolsVisible ? cameraToolbar(plot, pan) : null;
  function stopTimer() {
    window.clearTimeout(dismissTimer.current);
    dismissTimer.current = undefined;
  }
  function touchTools() {
    stopTimer();
    showTools(true);
    dismissTimer.current = window.setTimeout(() => {
      dismissTimer.current = undefined;
      showTools(hovering.current || keyboard.current);
    }, 3000);
  }
  useLayoutEffect(() => {
    const outside = (e: globalThis.PointerEvent) => {
      if (node.current?.contains(e.target as Node)) return;
      stopTimer();
      keyboard.current = false;
      hovering.current = false;
      showTools(false);
    };
    document.addEventListener("pointerdown", outside, true);
    return () => {
      document.removeEventListener("pointerdown", outside, true);
      stopTimer();
      showTools(false);
    };
  }, [showTools]);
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
    ) {
      const opened = open(point);
      if (e.pointerType === "touch" && opened === false) touchTools();
    }
    contactsNow.delete(e.pointerId);
    if (!contactsNow.size) {
      if (!cancel && e.pointerType === "touch" && dragged.current) touchTools();
      const hover =
        !cancel &&
        e.pointerType === "mouse" &&
        point.x >= plot.x &&
        point.x <= plot.x + plot.w &&
        point.y >= plot.y &&
        point.y <= plot.y + plot.h;
      if (!hover) clear();
      if (e.pointerType === "mouse") {
        hovering.current = hover;
        showTools(hover || keyboard.current);
      }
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
      onFocus={(e) => {
        keyboard.current =
          !e.currentTarget.hasAttribute("data-pointer-focus") &&
          e.target.matches(":focus-visible");
        if (keyboard.current) showTools(true);
        if (e.target instanceof HTMLButtonElement)
          focusTool(
            keyboard.current ? (e.target.dataset.cameraTool ?? "") : "",
          );
      }}
      onBlur={(e) => {
        if (e.currentTarget.contains(e.relatedTarget as Node | null)) return;
        delete e.currentTarget.dataset.pointerFocus;
        keyboard.current = false;
        focusTool("");
        showTools(hovering.current || dismissTimer.current !== undefined);
        clear();
      }}
      onPointerEnter={(e) => {
        if (e.pointerType !== "touch") {
          hovering.current = true;
          showTools(true);
        }
      }}
      onPointerLeave={(e) => {
        if (e.pointerType !== "touch") {
          hovering.current = false;
          showTools(keyboard.current || dismissTimer.current !== undefined);
        }
        clear();
      }}
      onContextMenu={(e) => e.preventDefault()}
      onPointerDown={(e) => {
        if (e.button < 0 || e.button > 2) return;
        if (e.pointerType === "touch") hovering.current = false;
        keyboard.current = false;
        focusTool("");
        e.currentTarget.dataset.pointerFocus = "true";
        if (e.target !== e.currentTarget) {
          e.preventDefault();
          if (e.pointerType === "touch") touchTools();
          return;
        }
        e.preventDefault();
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
        if (e.target !== e.currentTarget) return;
        if (
          e.pointerType !== "touch" &&
          !hovering.current &&
          !contacts.current.size
        ) {
          hovering.current = true;
          showTools(true);
        }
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
        keyboard.current = true;
        showTools(true);
        if (e.target !== e.currentTarget) return;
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
    >
      {toolbar?.buttons.map((button) => (
        <button
          type="button"
          key={button.id}
          className="hit"
          data-camera-tool={button.id}
          aria-label={button.label}
          title={button.label}
          style={{
            left: button.x - plot.x,
            top: button.y - plot.y,
            width: button.w,
            height: button.h,
          }}
          onPointerEnter={clear}
          onClick={() => {
            clear();
            switch (button.id) {
              case "out":
                camera.zoom(0.8);
                break;
              case "in":
                camera.zoom(1.25);
                break;
              case "pan":
                togglePan();
                break;
              case "fit":
                camera.reset();
                break;
            }
          }}
        />
      ))}
    </div>
  );
}
