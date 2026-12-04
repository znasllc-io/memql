import type { ChoiceInk, PlacedChoice, WorkChoice, WorkChoices } from "./workChoices";

export const maxSegments = 5;
const choiceIcons = ["device", "sun", "moon"] as const;
export type ChoiceIcon = typeof choiceIcons[number];

function hasChoiceIcon(item: {icon?: ChoiceIcon}) {
  return item.icon !== undefined && choiceIcons.includes(item.icon);
}

export function hasDistinctChoiceIcons(items: readonly {icon?: ChoiceIcon}[]): boolean {
  return items.length > 0 && items.every(hasChoiceIcon) &&
    new Set(items.map(item => item.icon)).size === items.length;
}
export interface Segment {
  index: number;
  count: number;
  showIcon: boolean;
}
const labelFont = "570 14px Inter, system-ui, sans-serif";
const detailFont = "450 13px Inter, system-ui, sans-serif";

export function exclusiveGroupEnd(items: WorkChoice[], start: number) {
  const first = items[start]!;
  let end = start + 1;
  if (first.exclusiveGroup) {
    while (end < items.length &&
      items[end]!.exclusiveGroup === first.exclusiveGroup &&
      items[end]!.group === first.group) end++;
  }
  return end;
}

// All hit targets share a row. Bound its width on a large canvas and measure
// labels and help text at the actual width available after the rail gutter.
export function measureSegments(
  c: CanvasRenderingContext2D,
  items: WorkChoice[],
  width: number,
  y: number,
  wrap: (
    ctx: CanvasRenderingContext2D,
    text: string,
    width: number,
  ) => string[],
  compact: boolean,
  icons: WorkChoices["choiceIcons"] = "auto",
) {
  if (
    items.length < 2 ||
    items.length > maxSegments ||
    width < items.length * 44
  )
    return null;
  c.font = labelFont;
  const distinctIcons = hasDistinctChoiceIcons(items);
  const dedicatedIcons = icons === "only" && distinctIcons;
  const preferred = dedicatedIcons ? 56 : Math.max(
    104,
    ...items.map((item) => c.measureText(item.title).width + 26),
  );
  const w = Math.min(width / items.length, preferred);
  const showIcon = dedicatedIcons ||
    (icons === "show" && items.some(hasChoiceIcon)) ||
    (icons === "auto" && items.every(hasChoiceIcon));
  const labelWidth = Math.max(1, w - 12);
  const iconsOnly = dedicatedIcons || (
    icons === "auto" && distinctIcons &&
    (compact ||
      items.some((item) => c.measureText(item.title).width > labelWidth)));
  const titles = items.map((item) =>
    iconsOnly ? [] : wrap(c, item.title, labelWidth),
  );
  const h = Math.max(
    44,
    (showIcon ? 22 : 0) + 16 * Math.max(...titles.map((t) => t.length)) + 18,
  );
  const cards: PlacedChoice[] = items.map((item, index) => ({
    item,
    x: index * w,
    y,
    w,
    h,
    title: titles[index]!,
    textWidth: labelWidth,
    detail: [],
    segment: { index, count: items.length, showIcon },
  }));
  c.font = detailFont;
  const detailWidth = (dedicatedIcons ? Math.min(width, 420) : items.length * w) - 6;
  const descriptions = items.map((item) => {
    const caption = iconsOnly ? [item.title, item.detail].filter(Boolean).join(" · ") : item.detail;
    return caption ? wrap(c, caption, detailWidth) : [];
  });
  const selected = items.findIndex((item) => item.selected);
  // Reserve room for every selection so a preview never moves the workspace
  // action or changes which settings fit on the page.
  const maxLines = Math.max(...descriptions.map((lines) => lines.length));
  const captionY = y + h + 9;
  const end = maxLines ? captionY + maxLines * 19 : y + h;
  return { cards, description: descriptions[selected] ?? [], captionY, end };
}

export function drawChoiceIcon(
  c: CanvasRenderingContext2D,
  icon: ChoiceIcon,
  x: number,
  y: number,
) {
  c.save();
  c.translate(x, y);
  c.lineWidth = 1.6;
  c.lineCap = "round";
  c.lineJoin = "round";
  c.beginPath();
  if (icon === "device") {
    c.roundRect(-8.5, -6.5, 17, 11, 2);
    c.moveTo(0, 4.5);
    c.lineTo(0, 7.5);
    c.moveTo(-4.5, 7.5);
    c.lineTo(4.5, 7.5);
  } else if (icon === "sun") {
    c.arc(0, 0, 4.1, 0, Math.PI * 2);
    for (let i = 0; i < 8; i++) {
      const a = (i * Math.PI) / 4;
      c.moveTo(7 * Math.cos(a), 7 * Math.sin(a));
      c.lineTo(9 * Math.cos(a), 9 * Math.sin(a));
    }
  } else {
    c.moveTo(-2.3, -8.2);
    c.bezierCurveTo(-11.3, -4.3, -8.1, 8.4, 1.1, 8.4);
    c.bezierCurveTo(4.7, 8.4, 7.7, 6.1, 8.9, 2.9);
    c.bezierCurveTo(1.1, 5.4, -4.9, -0.8, -2.3, -8.2);
    c.closePath();
  }
  c.stroke();
  c.restore();
}

export function drawSegment(
  c: CanvasRenderingContext2D,
  card: PlacedChoice,
  x: number,
  y: number,
  ink: ChoiceInk,
) {
  const { item, segment, w, h } = card;
  if (!segment) return;
  c.save();
  if (segment.index === 0) {
    c.beginPath();
    c.roundRect(x + 1, y + 1, w * segment.count - 2, h - 2, 13);
    c.fillStyle = ink.panel;
    c.fill();
    c.strokeStyle = ink.line;
    c.lineWidth = 1;
    c.stroke();
  }
  if (item.selected) {
    c.beginPath();
    c.roundRect(x + 3.5, y + 3.5, w - 7, h - 7, 10);
    c.fillStyle = ink.tint;
    c.fill();
    c.lineWidth = 1.3;
    c.strokeStyle = ink.accent;
    c.stroke();
  }
  const cx = x + w / 2;
  const textH = card.title.length * 16;
  let top = y + (h - textH - (segment.showIcon ? 22 : 0)) / 2;
  c.fillStyle = c.strokeStyle = item.selected ? ink.accent : ink.fg;
  if (segment.showIcon) {
    if (item.icon) drawChoiceIcon(c, item.icon, cx, top + 11);
    top += 22;
  }
  c.font = labelFont;
  c.textAlign = "center";
  c.textBaseline = "middle";
  for (const line of card.title) {
    c.fillText(line, cx, top + 8, w - 10);
    top += 16;
  }
  c.restore();
}
