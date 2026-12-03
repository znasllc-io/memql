import mark from "./mark.svg?raw";

export const productName = "Meli";
let outline: Path2D;

export function drawProductMark(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  size: number,
  color: string,
) {
  if (!outline) {
    const svg = new DOMParser().parseFromString(mark, "image/svg+xml");
    outline = new Path2D(svg.querySelector("path")!.getAttribute("d")!);
  }
  ctx.save();
  ctx.translate(x, y);
  ctx.scale(size / 96, size / 96);
  ctx.fillStyle = color;
  ctx.fill(outline, "evenodd");
  ctx.restore();
}
