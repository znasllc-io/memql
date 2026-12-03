export interface Camera {
  centerX: number;
  centerY: number;
  scale: number;
}
export interface Terrain {
  weight: number;
  status: number;
}
export interface Frame {
  agentX: number;
  activity: number;
  key: string;
  width: number;
  height: number;
  camera: Camera;
  angle: number;
  night: boolean;
  terrain: Terrain[];
  orbit: boolean;
}
export function graphics(canvas: HTMLCanvasElement): {
  draw(state: Frame, glyphs: HTMLCanvasElement): void;
  dispose(): void;
};
