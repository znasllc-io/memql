export interface VisualProgress {
  id: string;
  message: string;
  state: "loading" | "error";
}

type Box = { x: number; y: number; w: number; h: number };
const tau = 2 * Math.PI;
const beeCount = 33;
const captionFade = 280;

// The tightly clustered lead fans into three flight paths. The spacing opens
// and the wings grow smaller along the tail; no two bees trace the same circle.
function bee(c: CanvasRenderingContext2D, size: number, wing: number, night: boolean) {
  const ink = night ? "#e8dfce" : "#3a332c";
  const band = night ? "#665641" : "#c4a678";
  c.scale(size, size);
  function oval(x: number, y: number, rx: number, ry: number, tilt: number) {
    c.beginPath();
    c.ellipse(x, y, rx, ry, tilt, 0, tau);
    c.fill();
  }
  c.fillStyle = night ? "#a0aeb0" : "#899899";
  c.lineWidth = .44;
  c.strokeStyle = night ? "#d9d7c9" : "#514f45";
  for (const side of [-1, 1]) {
    oval(-.9, side * (2.8 + wing * .36), 3.9, 1.42, -side * (.48 + wing * .15));
    c.stroke();
  }
  c.fillStyle = ink;
  oval(-2.25, 0, 4.15, 2.55, 0);
  c.save();
  c.clip();
  c.strokeStyle = band;
  c.lineWidth = 1.03;
  for (const x of [-3.6, -1.3]) {
    c.beginPath();
    c.moveTo(x, -2.7);
    c.quadraticCurveTo(x - 1.35, 0, x, 2.7);
    c.stroke();
  }
  c.restore();
  oval(1.5, 0, 2.35, 2.15, 0);
  oval(4.3, 0, 1.44, 1.61, 0);
  c.strokeStyle = ink;
  c.lineWidth = .55;
  c.beginPath();
  c.moveTo(4.65, -.65);
  c.quadraticCurveTo(5.8, -2.2, 6.65, -1.9);
  c.moveTo(4.65, .65);
  c.quadraticCurveTo(5.8, 2.2, 6.65, 1.9);
  c.stroke();
}

export function paintSwarm(
  c: CanvasRenderingContext2D, cx: number, cy: number, radius: number,
  seconds: number, night: boolean,
) {
  if (radius <= 2) return;
  const scale = Math.min(1.18, radius / 55);
  for (let i = beeCount - 1; i >= 0; i--) {
    const t = i / (beeCount - 1), seed = i * 2.39996;
    const a = seconds * 1.36 - 1.0 - 5.79 * Math.pow(t, 1.37)
      + .032 * Math.sin(seconds * 2.2 + seed);
    const lane = Math.sin(seed) * (.115 - .04 * t);
    const ripple = .031 * Math.sin(3 * a + .45) + .027 * Math.sin(a * 5 + seed + seconds * 2.2);
    const r = radius * (1 + lane + ripple);
    const x = cx + Math.cos(a) * r;
    const y = cy + Math.sin(a) * r * .91;
    c.save();
    c.translate(x, y);
    c.rotate(a + Math.PI / 2 + .16 * Math.sin(seed + seconds * 2.7));
    c.globalAlpha = .97 - .25 * t;
    const size = scale * (1.04 - .24 * t + .10 * Math.cos(seed));
    bee(c, size, Math.sin(seconds * 12 + seed), night);
    c.restore();
  }
}

function wrapCaption(c: CanvasRenderingContext2D, text: string, width: number) {
  const lines: string[] = [];
  let line = "";
  for (const word of text.split(/\s+/)) {
    const next = line ? line + " " + word : word;
    if (line && c.measureText(next).width > width) {
      lines.push(line);
      line = word;
    } else line = next;
  }
  if (line) lines.push(line);
  return lines;
}

// Only this small transparent region is repainted and uploaded while a
// revision is visible. The rest of the UI atlas stays on the GPU.
export function progressTile() {
  const image = document.createElement("canvas");
  const c = image.getContext("2d")!;
  let previous: VisualProgress | undefined, priorMessage = "", captionAt = 0, began = 0;
  return {
    image,
    paint(progress: VisualProgress, middle: Box, sx: number, sy: number,
      night: boolean, now: number, reduced: boolean) {
      const w = Math.min(middle.w, 420), h = Math.min(middle.h, 218);
      const x = Math.round((middle.x + (middle.w - w) / 2) * sx);
      const y = Math.round((middle.y + (middle.h - h) / 2) * sy);
      const width = Math.floor(w * sx), height = Math.floor(h * sy);
      if (width < 1 || height < 1) return;
      if (image.width !== width) image.width = width;
      if (image.height !== height) image.height = height;
      c.setTransform(sx, 0, 0, sy, 0, 0);
      c.clearRect(0, 0, w, h);
      if (previous?.id !== progress.id || previous.state !== progress.state) {
        priorMessage = "";
        began = now;
      } else if (previous.message !== progress.message) {
        priorMessage = previous.message;
        captionAt = now;
      }
      previous = progress;
      c.font = "510 14px Inter, system-ui, sans-serif";
      c.fillStyle = night ? "#d3cdc2" : "#4f4940";
      c.textAlign = "center";
      c.textBaseline = "middle";
      const textW = Math.max(1, w - 12);
      const lines = wrapCaption(c, progress.message, textW);
      const phase = reduced || !priorMessage ? 1 : Math.min(1, (now - captionAt) / captionFade);
      const prior = phase < 1 ? wrapCaption(c, priorMessage, textW) : [];
      const captionH = Math.max(lines.length, prior.length) * 19;
      const loading = progress.state === "loading";
      const gap = loading ? Math.min(17, Math.max(3, (h - captionH) * .11)) : 0;
      const radius = loading ? Math.max(0, Math.min(69, (w - 8) / 2.6, (h - captionH - gap - 4) / 2.3)) : 0;
      const ringH = radius * 2.3;
      const top = (h - ringH - gap - captionH) / 2;
      if (loading) paintSwarm(c, w / 2, top + ringH / 2, radius, reduced ? 0 : (now - began) / 1000, night);
      const captionY = top + ringH + gap + captionH / 2;
      const show = (words: string[], opacity: number) => {
        if (opacity <= 0) return;
        c.globalAlpha = opacity;
        words.forEach((s, i) => c.fillText(s, w / 2, captionY + (i - (words.length - 1) / 2) * 19, textW));
      };
      show(prior, Math.max(0, 1 - phase * 2));
      show(lines, Math.max(0, phase * 2 - 1));
      c.globalAlpha = 1;
      return { x, y };
    },
  };
}
