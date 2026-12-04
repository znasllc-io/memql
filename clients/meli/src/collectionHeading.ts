export interface CollectionHeading {
  label: string;
  detail: string;
  announcement: string;
}

// Scale separation between independent groups with the available reading height.
export function collectionSectionGap(availableHeight = Infinity) {
  return Math.round(Math.min(36, Math.max(16, availableHeight / 10)));
}

// The window uses the same zero-based, end-exclusive offsets as Array.slice.
export function collectionHeading(
  noun: string,
  filtered: boolean,
  from: number,
  to: number,
  total: number,
): CollectionHeading {
  const label = filtered ? "Search results" : noun;
  let detail: string;
  if (total === 0) {
    detail = filtered ? "No matches" : "None available";
  } else if (from === 0 && to === total) {
    detail = filtered
      ? total + (total === 1 ? " match" : " matches")
      : total + " total";
  } else {
    const range = from + 1 === to ? String(to) : from + 1 + "–" + to;
    detail = range + " of " + total;
  }
  return { label, detail, announcement: label + ", " + detail };
}

const labelFont = "640 13px Inter, system-ui, sans-serif";
const detailFont = "480 12px Inter, system-ui, sans-serif";

function fit(c: CanvasRenderingContext2D, text: string, width: number) {
  if (c.measureText(text).width <= width) return text;
  if (c.measureText("…").width > width) return "";
  const chars = Array.from(text);
  while (chars.length && c.measureText(chars.join("") + "…").width > width)
    chars.pop();
  return chars.join("") + "…";
}

// Canvas' middle baseline centers the font's em square. The ink in "Apps"
// extends lower than the ink in a count, even at that same baseline.
function inkCenterOffset(metrics: TextMetrics) {
  const up = metrics.actualBoundingBoxAscent;
  const down = metrics.actualBoundingBoxDescent;
  return Number.isFinite(up) && Number.isFinite(down) && up + down > 0
    ? (down - up) / 2
    : 0;
}

export function drawCollectionHeading(
  c: CanvasRenderingContext2D,
  heading: CollectionHeading,
  x: number,
  centerY: number,
  width: number,
  ink: { fg: string; muted: string },
) {
  if (width <= 0) return;
  c.save();
  c.textAlign = "left";
  c.textBaseline = "middle";
  c.font = detailFont;
  const gap = 18;
  const detailMetrics = c.measureText(heading.detail);
  const detailWidth = detailMetrics.width;
  c.font = labelFont;
  // Even beside the options control, keep the count when a recognizable
  // start of the title and its ellipsis fit alongside it.
  const first = Array.from(heading.label)[0] ?? "";
  const minLabel = Math.min(c.measureText(heading.label).width, c.measureText(first + "…").width);
  const showBoth = width >= minLabel + gap + detailWidth;
  const label = fit(
    c,
    heading.label,
    showBoth ? width - detailWidth - gap : width,
  );
  c.fillStyle = ink.fg;
  c.fillText(label, x, centerY);
  if (showBoth) {
    const labelMetrics = c.measureText(label);
    const inkCenter = centerY + inkCenterOffset(labelMetrics);
    const labelEnd = x + labelMetrics.width;
    c.fillStyle = ink.muted;
    c.beginPath();
    c.arc(labelEnd + gap / 2, inkCenter, 1.6, 0, Math.PI * 2);
    c.fill();
    c.font = detailFont;
    c.fillText(
      heading.detail,
      labelEnd + gap,
      inkCenter - inkCenterOffset(detailMetrics),
    );
  }
  c.restore();
}
