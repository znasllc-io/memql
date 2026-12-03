import type { Camera, Terrain } from "./graphics.js";
export type HivePoint = [number, number, number];
export interface HiveCell {
  bucket: number;
  outline: boolean;
  memberId: string;
  groupIndex: number;
  kind: "comb" | "cell";
  x: number;
  y: number;
  radius: number;
  border: number;
  status: number;
  bounds: number[];
  center: HivePoint;
  top: HivePoint[];
  base: HivePoint[];
  inner: HivePoint[];
}
export interface HiveLayout {
  groups: Map<string, number>;
  tiles: {
    cells: HiveCell[];
    bounds: number[];
    kind: "comb" | "cell";
    outline: boolean;
  }[];
  cells: HiveCell[];
  anchors: HivePoint[];
}
export interface ProjectedPoint {
  x: number;
  y: number;
  depth: number;
}
export interface ProjectedCell {
  bucket: number;
  outline: boolean;
  memberId: string;
  groupIndex: number;
  polygon: ProjectedPoint[];
  base: ProjectedPoint[];
  inner: ProjectedPoint[];
  center: ProjectedPoint;
}
export const hiveElevation: number;
export function layoutHive(buckets: readonly Terrain[]): HiveLayout;
export function createHiveLayoutCache(): typeof layoutHive;
export function projectHive(
  hive: HiveLayout,
  camera: Camera,
  angle: number,
  elevation?: number,
): { anchors: ProjectedPoint[]; cells: ProjectedCell[] };
export function pickHive(
  cells: readonly ProjectedCell[],
  x: number,
  y: number,
): ProjectedCell | null;

export function hiveProjection(
  camera: Camera,
  angle: number,
  elevation?: number,
): (x: number, y: number, z: number) => ProjectedPoint;
export function projectedBounds(
  bounds: number[],
  project: ReturnType<typeof hiveProjection>,
): { left: number; right: number; top: number; bottom: number };
export function pickHiveAt(
  layout: HiveLayout,
  camera: Camera,
  angle: number,
  elevation: number,
  x: number,
  y: number,
): ProjectedCell | null;
