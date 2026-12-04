export interface CollectionHeading {
  label: string;
  detail: string;
  announcement: string;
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
  const detailWidth = c.measureText(heading.detail).width;
  c.font = labelFont;
  const showBoth =
    width >=
    gap + Math.min(c.measureText(heading.label).width, 48) + detailWidth;
  const label = fit(
    c,
    heading.label,
    showBoth ? width - detailWidth - gap : width,
  );
  c.fillStyle = ink.fg;
  c.fillText(label, x, centerY);
  if (showBoth) {
    const end = x + c.measureText(label).width;
    c.fillStyle = ink.muted;
    c.beginPath();
    c.arc(end + gap / 2, centerY, 1.6, 0, 2 * Math.PI);
    c.fill();
    c.font = detailFont;
    c.fillText(heading.detail, end + gap, centerY);
  }
  c.restore();
}
