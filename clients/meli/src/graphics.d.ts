import type { HiveLayout } from "./hiveGeometry.js";
export interface Camera {
  centerX: number;
  centerY: number;
  scale: number;
}
export interface Terrain {
  key: string;
  hiveKind: "cell" | "comb";
  status: number;
}
export interface Frame {
  agentX: number;
  productMark?: { x: number; y: number; size: number };
  activity: number;
  key: string;
  width: number;
  height: number;
  camera: Camera;
  angle: number;
  elevation?: number;
  hiveBounds?: { x: number; y: number; w: number; h: number };
  emptyInk?: {
    x: number;
    y: number;
    w: number;
    h: number;
    emphasized: boolean;
  };
  night: boolean;
  terrain: Terrain[];
  hive?: HiveLayout;
  orbit: boolean;
}
export function graphics(canvas: HTMLCanvasElement): {
  maxSurfaceSize: number;
  moveHive(camera: Camera, angle: number, elevation: number): void;
  draw(state: Frame, glyphs: HTMLCanvasElement): void;
  dispose(): void;
};
