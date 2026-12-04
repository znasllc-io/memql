import type { HiveLayout } from "./hiveGeometry.js";
export interface Camera {
  centerX: number;
  centerY: number;
  scale: number;
}
export interface Terrain {
  group?: string;
  region?: string;
  order?: number;
  outline?: boolean;
  key: string;
  hiveKind: "cell" | "comb";
  status: number;
}
export interface DeckFrame {
  entry?: import("./journeyRail").JourneyTurn;
  rail?: import("./deckRail").RailGeometry & { ink: string };
  progress?: import("./swarmProgress").VisualProgress;
  revision: number;
  suspended?: boolean;
  trail?: {
    workspace: string;
    group: string;
    authority: string;
    fit?: string;
    turn?: {
      serial: number;
      allowLayoutChange?: boolean;
      from: string;
      to: string;
      direction: "forward" | "backward";
    };
  };
  page: number;
  box: { x: number; y: number; w: number; h: number };
}
export interface Frame {
  deck?: DeckFrame;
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
  night: boolean;
  terrain: Terrain[];
  hive?: HiveLayout;
  orbit: boolean;
}
export function graphics(canvas: HTMLCanvasElement): {
  maxSurfaceSize: number;
  isDeckTurning(): boolean;
  highlightHive(groupIndex: number): void;
  moveHive(camera: Camera, angle: number, elevation: number): void;
  draw(state: Frame, glyphs: HTMLCanvasElement): void;
  dispose(): void;
};
