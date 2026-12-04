export const hiveStatusLabels = [
  "Finished",
  "In progress",
  "Needs attention",
  "Planned",
] as const;

export function drawHiveStatusMark(
  c: CanvasRenderingContext2D,
  status: number | undefined,
  x: number,
  y: number,
  ink: string,
) {
  c.lineWidth = 1.5;
  c.strokeStyle = c.fillStyle = ink;
  c.beginPath();
  if (status === 3) {
    c.roundRect(x - 5, y - 4, 10, 9, 2);
    c.moveTo(x - 5, y - 1);
    c.lineTo(x + 5, y - 1);
  } else if (status === 2) {
    c.moveTo(x, y - 5);
    c.lineTo(x + 5, y);
    c.lineTo(x, y + 5);
    c.lineTo(x - 5, y);
    c.closePath();
  } else {
    c.arc(x, y, 3.5, status === 1 ? 0.6 : 0, Math.PI * 2);
  }
  if (status === 0) c.fill();
  else c.stroke();
}

// Use the same marks as the work rows. Wrap the four labels together so the
// key occupies a stable amount of space as work changes state.
export function drawHiveLegend(
  c: CanvasRenderingContext2D,
  x: number,
  top: number,
  available: number,
  colors: readonly string[],
) {
  const inset = 16,
    gap = 14,
    lineHeight = 20;
  const widths = hiveStatusLabels.map(
    (label) => inset + c.measureText(label).width,
  );
  const oneRow = widths.reduce((sum, width) => sum + width, gap * 3);
  const firstColumn = Math.max(widths[0]!, widths[2]!) + gap;
  const twoColumns = firstColumn + Math.max(widths[1]!, widths[3]!);
  const columns = oneRow <= available ? 4 : twoColumns <= available ? 2 : 1;
  let left = x;
  c.save();
  c.textBaseline = "middle";
  for (const [index, label] of hiveStatusLabels.entries()) {
    const column = index % columns;
    if (column === 0) left = x;
    else if (columns === 2) left = x + firstColumn;
    const y = top + (Math.floor(index / columns) + 0.5) * lineHeight;
    drawHiveStatusMark(c, index, left + 5, y, colors[index]!);
    c.fillText(label, left + inset, y);
    left += widths[index]! + gap;
  }
  c.restore();
  return {
    width:
      columns === 4 ? oneRow : columns === 2 ? twoColumns : Math.max(...widths),
    height: Math.ceil(hiveStatusLabels.length / columns) * lineHeight,
  };
}
