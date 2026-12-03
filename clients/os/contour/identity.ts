export const productName = "Canvas";
const paths = ["M4 22Q13 3 22 6Q29 8 22 17Q16 24 10 21Q18 21 22 13Q26 6 19 10Q13 14 8 24Z"];

export function drawProductMark(ctx: CanvasRenderingContext2D, x: number, y: number, size: number, color: string) {
  ctx.save();
  ctx.translate(x, y);
  ctx.scale(size / 32, size / 32);
  ctx.fillStyle = color;
  for (const path of paths) ctx.fill(new Path2D(path), "evenodd");
  ctx.restore();
}
