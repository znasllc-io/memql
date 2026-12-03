import type { Camera } from "./graphics.js";
import { hiveElevation } from "./hiveGeometry.js";
import { hiveAngle } from "./hiveViewport";
import type { CanvasPosition } from "./navigation";

export interface Plot {
  x: number;
  y: number;
  w: number;
  h: number;
}
export interface Point {
  x: number;
  y: number;
}
export interface HivePose {
  angle: number;
  elevation: number;
  zoom: number;
  panX: number;
  panY: number;
}

const home: HivePose = {
  angle: hiveAngle,
  elevation: hiveElevation,
  zoom: 1,
  panX: 0,
  panY: 0,
};
const clamp = (n: number, low: number, high: number) =>
  Math.max(low, Math.min(high, n));

/** Camera changes go straight to WebGL; the label texture and React tree stay still. */
export class HiveCamera {
  private base: Camera = { centerX: 0, centerY: 0, scale: 1 };
  private plot: Plot = { x: 0, y: 0, w: 1, h: 1 };
  private place = "";
  private position?: CanvasPosition;
  private fitPose: HivePose = home;
  pose: HivePose = { ...home };

  constructor(
    private readonly paint: (
      camera: Camera,
      angle: number,
      elevation: number,
    ) => void,
  ) {}

  mount(
    place: string,
    plot: Plot,
    base: Camera | ((angle: number, elevation: number) => Camera),
    position?: CanvasPosition,
  ) {
    if (this.place !== place || this.position !== position) {
      this.place = place;
      this.position = position;
      this.pose = { ...(position?.hiveCamera ?? home) };
      this.fitPose = {
        ...home,
        angle: this.pose.angle,
        elevation: this.pose.elevation,
      };
    }
    this.base =
      typeof base === "function"
        ? base(this.fitPose.angle, this.fitPose.elevation)
        : base;
    this.plot = plot;
  }

  get camera(): Camera {
    return {
      centerX: this.base.centerX + this.pose.panX * this.plot.w,
      centerY: this.base.centerY + this.pose.panY * this.plot.h,
      scale: this.base.scale * this.pose.zoom,
    };
  }

  private update(pose: HivePose) {
    // Preserve the normalized frame on resize. At maximum zoom every edge is
    // reachable, and Reset always returns to the fitted overview.
    const range = Math.max(1, pose.zoom);
    this.pose = {
      ...pose,
      panX: clamp(pose.panX, -range, range),
      panY: clamp(pose.panY, -range, range),
    };
    if (this.position) this.position.hiveCamera = this.pose;
    this.paint(this.camera, this.pose.angle, this.pose.elevation);
  }

  orbit(dx: number, dy: number) {
    this.update({
      ...this.pose,
      angle: (this.pose.angle + dx * 0.008) % (2 * Math.PI),
      elevation: clamp(this.pose.elevation + dy * 0.007, -1.32, 1.32),
    });
  }

  pan(dx: number, dy: number) {
    this.update({
      ...this.pose,
      panX: this.pose.panX + dx / this.plot.w,
      panY: this.pose.panY + dy / this.plot.h,
    });
  }

  zoom(factor: number, at?: Point, to = at) {
    if (!(factor > 0) || !Number.isFinite(factor)) return;
    const zoom = clamp(this.pose.zoom * factor, 0.4, 20);
    const scale = zoom / this.pose.zoom;
    const pivot = at ?? {
      x: this.plot.x + this.plot.w / 2,
      y: this.plot.y + this.plot.h / 2,
    };
    const dest = to ?? pivot;
    const { centerX, centerY } = this.camera;
    this.update({
      ...this.pose,
      zoom,
      panX:
        this.pose.panX +
        (dest.x - pivot.x + (centerX - pivot.x) * (scale - 1)) / this.plot.w,
      panY:
        this.pose.panY +
        (dest.y - pivot.y + (centerY - pivot.y) * (scale - 1)) / this.plot.h,
    });
  }

  reset() {
    this.update({ ...this.fitPose });
  }
}
