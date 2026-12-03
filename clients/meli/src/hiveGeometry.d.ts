import type { Camera, Terrain } from "./graphics.js";
export type HivePoint = [number, number, number];
export interface HiveCell {
  bucket: number;
  memberId: string;
  status: number;
  center: HivePoint;
  top: HivePoint[];
  base: HivePoint[];
  inner: HivePoint[];
}
export interface HiveLayout {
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
  memberId: string;
  polygon: ProjectedPoint[];
  base: ProjectedPoint[];
  inner: ProjectedPoint[];
  center: ProjectedPoint;
}
export const hiveElevation: number;
export function layoutHive(buckets: readonly Terrain[]): HiveLayout;
export function projectHive(
  hive: HiveLayout,
  camera: Camera,
  angle: number,
): { anchors: ProjectedPoint[]; cells: ProjectedCell[] };
export function pickHive(
  cells: readonly ProjectedCell[],
  x: number,
  y: number,
): ProjectedCell | null;
