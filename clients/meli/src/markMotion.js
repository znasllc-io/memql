// During the quiet intervals the mark has no animation frame scheduled.
export function sporadicMark(update, idle = () => true) {
  const preference = matchMedia("(prefers-reduced-motion: reduce)");
  let timer = 0, frame = 0, amount = 0, disposed = false;
  function allowed() {
    return !disposed && !document.hidden && !preference.matches;
  }
  function schedule(first = false) {
    if (!allowed()) return;
    const delay = first ? 9000 + Math.random() * 9000 : 45000 + Math.random() * 55000;
    timer = window.setTimeout(start, delay);
  }
  function sample(next) {
    if (next === amount) return;
    amount = next;
    update(amount);
  }
  function start() {
    if (!allowed()) return;
    if (!idle()) { schedule(); return; }
    const began = performance.now();
    function tick(now) {
      if (!allowed() || !idle()) {
        sample(0);
        schedule();
        return;
      }
      const t = Math.min(1, (now - began) / 950);
      if (t < 1) {
        sample(Math.sin(Math.PI * t) ** 2);
        frame = requestAnimationFrame(tick);
      } else {
        sample(0);
        schedule();
      }
    }
    frame = requestAnimationFrame(tick);
  }
  function reset() {
    clearTimeout(timer);
    cancelAnimationFrame(frame);
    sample(0);
    schedule();
  }
  preference.addEventListener("change", reset);
  document.addEventListener("visibilitychange", reset);
  schedule(true);
  return () => {
    disposed = true;
    clearTimeout(timer);
    cancelAnimationFrame(frame);
    preference.removeEventListener("change", reset);
    document.removeEventListener("visibilitychange", reset);
  };
}

// Warp only the lifted outer lip of the approved 96-unit mark. Coordinates
// outside the ink nib sample the original compositor texture exactly.
export const markCompositor = `#version 300 es
precision highp float;
in vec2 uv;
out vec4 c;
uniform sampler2D tex;
uniform vec2 canvasSize;
uniform vec3 markBox;
uniform float markLift;
uniform vec4 emptyBox;
uniform float emptyLift;
void main() {
  vec2 sampleUV = vec2(uv.x, 1. - uv.y);
  if (markLift > 0. && markBox.z > 0.) {
    vec2 local = (sampleUV * canvasSize - markBox.xy) * (96. / markBox.z);
    vec2 pivot = vec2(83.5, 21.);
    vec2 distanceToTip = (local - pivot) * vec2(.85, 1.4);
    float reach = 1. - smoothstep(1., 16., length(distanceToTip));
    sampleUV -= vec2(-3., -4.5) * (markBox.z / 96.) * reach * markLift / canvasSize;
  }
  if (emptyLift > 0. && emptyBox.w > 0.) {
    vec2 local = (sampleUV * canvasSize - emptyBox.xy) / emptyBox.zw;
    // Keep the edge and caption stationary while the engraved hive lifts into the light.
    float edge = min(min(local.x, 1.-local.x), min(local.y, 1.-local.y));
    float weight = smoothstep(0., .16, edge) * clamp(1. - local.y, 0., 1.);
    sampleUV -= vec2(.008, -.022) * emptyBox.zw * weight * emptyLift / canvasSize;
  }
  c = texture(tex, sampleUV);
}`;
