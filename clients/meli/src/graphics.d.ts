import type { HiveLayout } from "./hiveGeometry.js";
export interface Camera {
  centerX: number;
  centerY: number;
  scale: number;
}
export interface Terrain {
  key?: string;
  members?: readonly { id: string; status: number }[];
  weight: number;
  status: number;
}
export interface Frame {
  agentX: number;
  productMark?: {x: number; y: number; size: number};
  activity: number;
  key: string;
  width: number;
  height: number;
  camera: Camera;
  angle: number;
  night: boolean;
  terrain: Terrain[];
  hive?: HiveLayout;
  orbit: boolean;
}
export function graphics(canvas: HTMLCanvasElement): {
  draw(state: Frame, glyphs: HTMLCanvasElement): void;
  dispose(): void;
};
