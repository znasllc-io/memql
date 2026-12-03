// The vacant Hive is a single ink illustration. Its contours and entrance
// belong to the shell, so none of them can be mistaken for selectable work.
const tau = Math.PI * 2;
const radii = [9, 26, 41, 53, 63, 71, 77, 81, 84, 85, 84, 82, 78];
const segments = 90;

function contour(layer: number, angle: number, drop = 0) {
  const radius = radii[layer]!;
  const variation =
    1 +
    0.025 * Math.cos(3 * angle + layer * 0.075) +
    0.016 * Math.sin(5 * angle + 0.68);
  const r = radius * variation - drop * 0.27;
  const x = Math.cos(angle) * r - 5 + 0.42 * layer;
  const y =
    -62 +
    layer * 8.05 +
    (layer === 0 ? 3.8 : 0) +
    drop +
    Math.sin(angle) * (r * 0.2 + 0.7) +
    Math.cos(angle * 2 + 0.63) * r * 0.023 +
    Math.sin(angle * 3 + layer * 0.11) * r * 0.022;
  return { x, y };
}

function trace(
  path: Path2D,
  layer: number,
  drop: number,
  start: number,
  end: number,
  connect = false,
) {
  const count = Math.ceil((Math.abs(end - start) / tau) * segments);
  for (let i = 0; i <= count; i++) {
    const { x, y } = contour(layer, start + ((end - start) * i) / count, drop);
    if (i || connect) path.lineTo(x, y);
    else path.moveTo(x, y);
  }
}

function makeContours() {
  return radii.map((radius, layer) => {
    const cap = new Path2D();
    trace(cap, layer, 0, 0, tau);
    cap.closePath();
    const face = new Path2D();
    trace(face, layer, 0, 0, Math.PI);
    trace(face, layer, 4.75, Math.PI, 0, true);
    face.closePath();

    const seam = new Path2D(),
      rim = new Path2D(),
      etching = new Path2D();
    trace(seam, layer, 4.6, 0.018, Math.PI - 0.016);
    trace(rim, layer, 0, 0.015, Math.PI - 0.006);
    trace(etching, layer, -1.9, 0.46 + layer * 0.045, 2.72 - layer * 0.015);
    const grain = new Path2D();
    const count = Math.floor(radius / 2.5);
    for (let i = 0; i < count; i++) {
      const vary = Math.sin((i + 3) * 151.7 + layer * 49.9);
      const angle = 0.1 + (Math.PI - 0.2) * ((i + 0.5 + vary * 0.3) / count);
      trace(grain, layer, 2.4 + vary * 0.9, angle, angle + 0.02 + 0.01 * vary);
    }
    return { cap, face, seam, rim, grain, etching };
  });
}

let shellContours: ReturnType<typeof makeContours> | undefined;

function bee(ctx: CanvasRenderingContext2D, dark: boolean, flutter: number) {
  ctx.save();
  ctx.translate(95 - 4 * flutter, -27 - 3 * flutter);
  ctx.rotate(-0.44 + 0.11 * flutter);
  ctx.fillStyle = dark ? "#d5cbbd" : "#524a40";
  ctx.strokeStyle = ctx.fillStyle;
  ctx.lineWidth = 0.74;
  ctx.lineCap = "round";
  ctx.beginPath();
  ctx.moveTo(0, -1.2);
  ctx.bezierCurveTo(0, -5.5 - flutter * 1.5, 4, -8.6, 5.7, -7.1);
  ctx.bezierCurveTo(7.1, -5, 3, -2.1, 0, -1.2);
  ctx.fill();
  ctx.beginPath();
  ctx.moveTo(0.5, -1.3);
  ctx.bezierCurveTo(2.7, -4.2, 9.6, -5.4 - flutter, 9.1, -2.8);
  ctx.quadraticCurveTo(6.5, -0.4, 0.5, -1.3);
  ctx.stroke();
  ctx.beginPath();
  ctx.moveTo(8, 2.7);
  ctx.bezierCurveTo(2, 5.4, -2.1, 3.1, -1.4, 0.9);
  ctx.bezierCurveTo(-0.6, -2, 5.4, -0.9, 8, 2.7);
  ctx.fill();
  ctx.beginPath();
  ctx.ellipse(-1.9, -0.4, 2.9, 2.6, -0.3, 0, tau);
  ctx.ellipse(-5.1, -0.1, 1.6, 1.75, 0, 0, tau);
  ctx.fill();
  ctx.beginPath();
  ctx.moveTo(-5.1, -1.2);
  ctx.quadraticCurveTo(-6.6, -3.7, -8.0, -3.6);
  ctx.moveTo(-1.7, 1.4);
  ctx.lineTo(-1.6, 3.7);
  ctx.lineTo(-3.2, 4.5);
  ctx.stroke();
  ctx.strokeStyle = dark ? "#3a3631" : "#ede6d8";
  ctx.lineWidth = 1;
  ctx.beginPath();
  ctx.moveTo(2.1, -0.45);
  ctx.quadraticCurveTo(2.8, 1.4, 1.5, 3.45);
  ctx.moveTo(4.9, 0.1);
  ctx.quadraticCurveTo(5.5, 2.0, 4.4, 3.6);
  ctx.stroke();
  ctx.restore();
}

export function drawEmptyHive(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  dark: boolean,
  emphasis: number,
): void {
  if (w <= 0 || h <= 0) return;
  const scale = Math.min(w / 237, h / 164);
  ctx.save();
  ctx.translate(w * 0.5, h * 0.5);
  ctx.scale(scale, scale);

  // A barely lit pool anchors the suspended paper shell to the canvas.
  ctx.save();
  ctx.translate(-1, 69);
  ctx.scale(1, 0.13);
  const shadow = ctx.createRadialGradient(0, 0, 0, 0, 0, 84);
  shadow.addColorStop(0, dark ? "rgba(0,0,0,.52)" : "rgba(55,44,32,.19)");
  shadow.addColorStop(0.5, dark ? "rgba(0,0,0,.22)" : "rgba(55,44,32,.075)");
  shadow.addColorStop(1, "rgba(45,38,32,0)");
  ctx.fillStyle = shadow;
  ctx.fillRect(-84, -84, 168, 168);
  ctx.restore();

  ctx.translate(-4, -1.4);
  ctx.rotate(-0.06);
  const mouth = new Path2D();
  mouth.moveTo(9.4, 34.8);
  mouth.bezierCurveTo(8.3, 29.7, 8.9, 23.1, 10.3, 19.9);
  mouth.lineTo(15, 13.3);
  mouth.quadraticCurveTo(16.5, 11.2, 19, 11.3);
  mouth.lineTo(25.1, 11.8);
  mouth.quadraticCurveTo(27.2, 12, 28.9, 14.5);
  mouth.lineTo(33.3, 21.5);
  mouth.quadraticCurveTo(34.5, 24.5, 34.2, 30.8);
  mouth.lineTo(33.7, 34.8);
  mouth.bezierCurveTo(27, 38.3, 16.4, 38.2, 9.4, 34.8);
  mouth.closePath();

  const side = ctx.createLinearGradient(-80, -15, 79, 20);
  const paper = ctx.createLinearGradient(-76, -19, 80, 24);
  const edge = ctx.createLinearGradient(-84, 0, 85, 0);
  for (const [
    at,
    lightSide,
    darkSide,
    lightPaper,
    darkPaper,
    lightEdge,
    darkEdge,
  ] of [
    [0, "#776d5f", "#665f54", "#d8d0bd", "#aaa091", "#bab09b", "#c8bdac"],
    [0.28, "#ab9e88", "#8c8376", "#e8e1d3", "#bcb1a0", "#e7dfce", "#ded4c1"],
    [0.57, "#7a7061", "#5b564f", "#d0c5ae", "#8c8477", "#c7bca6", "#ab9f90"],
    [1, "#3a3936", "#282829", "#a29783", "#59564f", "#8b816e", "#827b6f"],
  ] as const) {
    side.addColorStop(at, dark ? darkSide : lightSide);
    paper.addColorStop(at, dark ? darkPaper : lightPaper);
    edge.addColorStop(at, dark ? darkEdge : lightEdge);
  }

  ctx.save();
  const shell = new Path2D();
  shell.rect(-100, -74, 202, 144);
  shell.addPath(mouth);
  ctx.clip(shell, "evenodd");
  ctx.lineJoin = "round";
  ctx.lineCap = "round";
  const contours = (shellContours ??= makeContours());
  for (let i = contours.length - 1; i >= 0; i--) {
    const { cap, face, seam, rim, grain, etching } = contours[i]!;
    ctx.fillStyle = paper;
    ctx.fill(cap);

    if (i > 0) {
      // Each raised edge casts a little ink into the paper ledge below it.
      ctx.save();
      ctx.clip(cap);
      ctx.translate(1.5, 2.2);
      ctx.fillStyle = dark ? "rgba(21,20,20,.32)" : "rgba(61,53,42,.21)";
      ctx.fill(contours[i - 1]!.cap);
      ctx.restore();
    }

    ctx.fillStyle = side;
    ctx.fill(face);
    ctx.strokeStyle = dark ? "#222121" : "#5c554a";
    ctx.lineWidth = 0.85;
    ctx.stroke(seam);
    ctx.strokeStyle = edge;
    ctx.lineWidth = 1.1 + 0.23 * emphasis;
    ctx.stroke(rim);
    ctx.strokeStyle = dark ? "rgba(54,47,42,.32)" : "rgba(104,89,70,.26)";
    ctx.lineWidth = 0.52;
    ctx.stroke(etching);
    ctx.strokeStyle = dark ? "rgba(234,216,189,.27)" : "rgba(245,234,210,.34)";
    ctx.lineWidth = 0.65;
    ctx.stroke(grain);
  }
  ctx.restore();

  ctx.save();
  ctx.clip(mouth);
  const inside = ctx.createLinearGradient(10, 13, 29, 41);
  inside.addColorStop(0, "#1b1a19");
  inside.addColorStop(0.57, dark ? "#202021" : "#34312d");
  inside.addColorStop(1, dark ? "#48433a" : "#665c4c");
  ctx.fillStyle = inside;
  ctx.fill(mouth);
  ctx.translate(-2.6, -1.0);
  ctx.strokeStyle = dark ? "#6f685c" : "#857a66";
  ctx.lineWidth = 2.1;
  ctx.stroke(mouth);
  ctx.restore();
  ctx.strokeStyle = dark ? "#b1a48e" : "#bcb19b";
  ctx.lineWidth = 1;
  ctx.beginPath();
  ctx.moveTo(9.4, 35.2);
  ctx.bezierCurveTo(15.2, 37.9, 26.5, 38.3, 33.8, 35.0);
  ctx.stroke();

  if (emphasis > 0) {
    // Warm the entrance as the user approaches. Keep the surrounding bands still.
    ctx.save();
    ctx.globalAlpha *= emphasis;
    ctx.strokeStyle = dark ? "#f5dec1" : "#594735";
    ctx.lineWidth = 1.45;
    ctx.stroke();
    ctx.restore();
  }

  bee(ctx, dark, emphasis);
  ctx.restore();
}
