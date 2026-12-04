// Sample each sheet through an inverse perspective projection. Coordinates and
// clipping are in CSS pixels so the rail, footer and surrounding canvas stay still.
export const deckCompositor = `
uniform sampler2D oldPage;
uniform vec4 deckBox;
uniform float deckPhase;
uniform float deckDirection;
vec4 sheet(sampler2D atlas, vec2 point, float offset) {
  vec2 halfSize = deckBox.zw * .5;
  vec2 local = (point - deckBox.xy - halfSize -
    vec2(0., offset * min(65., deckBox.w * .28))) / halfSize;
  float pitch = -.28 * offset;
  float perspective = .36 * sin(pitch);
  local.y /= cos(pitch) - local.y * perspective;
  local.x *= 1. + local.y * perspective;
  if (any(greaterThan(abs(local), vec2(1.)))) return vec4(0.);
  return texture(atlas, (deckBox.xy + halfSize * (local + 1.)) / canvasSize);
}
vec4 turnPage(vec2 point) {
  float leave = smoothstep(0., .76, deckPhase);
  float enter = 1. - smoothstep(.19, 1., deckPhase);
  vec4 before = sheet(oldPage, point, -deckDirection * leave);
  vec4 after = sheet(tex, point, deckDirection * enter);
  float a = before.a * (1. - smoothstep(.01, .65, deckPhase));
  float b = after.a * smoothstep(.21, .97, deckPhase);
  return vec4((before.rgb * a + after.rgb * b) / max(a + b, .0001), min(1., a + b));
}`;

export const deckDuration = 320;
export function sameDeck(a, b) {
  return (
    !!a &&
    !!b &&
    a.revision === b.revision &&
    a.box.x === b.box.x &&
    a.box.y === b.box.y &&
    a.box.w === b.box.w &&
    a.box.h === b.box.h
  );
}
