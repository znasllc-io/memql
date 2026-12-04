// Sample each sheet through an inverse perspective projection. Coordinates and
// clipping are in CSS pixels so the rail, footer and surrounding canvas stay still.
export const deckCompositor = `
uniform sampler2D oldPage;
uniform vec4 deckBox;
uniform vec4 oldBox;
uniform float oldCanvasHeight;
uniform float deckPhase;
uniform float deckDirection;
uniform vec4 railGeometry; // x, y, step, visible stops on each side
uniform vec2 railPages; // continuous cursor, number of pages
uniform vec3 railInk;

vec4 pageIndicator(vec2 point, vec4 beneath) {
  if (railGeometry.z <= 0. || abs(point.x - railGeometry.x) > 6.) return beneath;
  float page = floor(railPages.x + (point.y - railGeometry.y) / railGeometry.z + .5);
  float offset = page - railPages.x;
  float away = abs(offset);
  if (page < 0. || page >= railPages.y || away >= railGeometry.w + 1.) return beneath;
  vec2 center = railGeometry.xy + vec2(0., offset * railGeometry.z);
  float radius = mix(4.5, 3., min(away, 1.)) - .65 * clamp(away - 1., 0., 1.);
  float opacity = mix(1., .50, min(away, 1.)) * exp(-.65 * max(0., away - 1.));
  opacity *= clamp(railGeometry.w + 1. - away, 0., 1.);
  float distanceToInk = length(point - center) - radius;
  float aa = max(fwidth(distanceToInk), .25);
  float alpha = opacity * (1. - smoothstep(-.5 * aa, .5 * aa, distanceToInk));
  float combined = alpha + beneath.a * (1. - alpha);
  return vec4((railInk * alpha + beneath.rgb * beneath.a * (1. - alpha)) / max(combined, .0001), combined);
}
vec4 sheet(sampler2D atlas, vec2 point, float offset, vec4 sourceBox, float sourceHeight) {
  vec2 halfSize = deckBox.zw * .5;
  vec2 local = (point - deckBox.xy - halfSize -
    vec2(0., offset * min(65., deckBox.w * .28))) / halfSize;
  float pitch = -.28 * offset;
  float perspective = .36 * sin(pitch);
  local.y /= cos(pitch) - local.y * perspective;
  local.x *= 1. + local.y * perspective;
  // A filter can reserve a different footer height. Keep original pixel
  // positions on the first frame and never sample either header or footer.
  vec2 samplePoint = deckBox.xy + halfSize * (1. + local);
  if (any(lessThan(samplePoint,sourceBox.xy)) ||
      any(greaterThanEqual(samplePoint,sourceBox.xy + sourceBox.zw))) return vec4(0.);
  return texture(atlas, samplePoint / vec2(canvasSize.x, sourceHeight));
}
vec4 turnPage(vec2 point) {
  float leave = smoothstep(0., .76, deckPhase);
  float enter = 1. - smoothstep(.19, 1., deckPhase);
  vec4 before = sheet(oldPage, point, -deckDirection * leave, oldBox, oldCanvasHeight);
  vec4 after = sheet(tex, point, deckDirection * enter, deckBox, canvasSize.y);
  float a = before.a * (1. - smoothstep(.01, .65, deckPhase));
  float b = after.a * smoothstep(.21, .97, deckPhase);
  return vec4((before.rgb * a + after.rgb * b) / max(a + b, .0001), min(1., a + b));
}`;

export const deckDuration = 320;
export function sameDeck(a, b, inFlight = false) {
  // A fresh assessment can add its action row during the roll. Keep the
  // original sheet and clock while the same destination changes height.
  const pending = a?.trail?.turn, current = b?.trail?.turn;
  const sameArrival = inFlight && !!pending && current?.allowLayoutChange &&
    pending.serial === current.serial && pending.from === current.from &&
    current.to === b.trail.group && pending.to === current.to && a.page === b.page;
  return (
    !!a &&
    !!b &&
    a.revision === b.revision &&
    a.trail?.authority === b.trail?.authority &&
    a.trail?.workspace === b.trail?.workspace &&
    a.trail?.group === b.trail?.group &&
    a.trail?.fit === b.trail?.fit &&
    a.box.x === b.box.x &&
    a.box.w === b.box.w &&
    ((a.box.y === b.box.y && a.box.h === b.box.h) || sameArrival)
  );
}

export function turnDirection(a, b) {
  if (!a || !b || b.suspended) return 0;
  if (sameDeck(a, b) && !a.suspended) return Math.sign(b.page - a.page);
  const previous = a.trail,
    current = b.trail,
    turn = current?.turn;
  if (
    !previous ||
    !current ||
    !turn ||
    !current.authority ||
    previous.workspace !== current.workspace ||
    previous.authority !== current.authority ||
    (!turn.allowLayoutChange && previous.fit !== current.fit) ||
    turn.from !== previous.group ||
    turn.to !== current.group ||
    turn.from === turn.to ||
    turn.serial <= (previous.turn?.serial ?? -1)
  )
    return 0;
  // A destination can be inserted at a particular fitted page of a group.
  if (a.rail && b.rail && a.rail.active !== b.rail.active)
    return Math.sign(b.rail.active - a.rail.active);
  return turn.direction === "forward" ? 1 : -1;
}


// A finished revision replaces its own progress group. Keep the old swarm
// for the fade only inside the same authenticated trail and workspace.
export function revealsRevision(previous, current) {
  const from = previous?.trail;
  const to = current?.trail;
  return !!previous?.progress && !current?.suspended &&
    (!current?.progress || previous.progress.state !== current.progress.state) &&
    !!from?.authority && !!to && from.authority === to.authority &&
    from.workspace === to.workspace && from.group === to.group;
}
