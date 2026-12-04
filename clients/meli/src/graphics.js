import { deckDuration, revealsRevision, sameDeck, turnDirection } from "./deckMotion.js";
import { progressTile } from "./swarmProgress";
import { markCompositor, sporadicMark } from "./markMotion.js";
import { hiveSurface } from "./hiveSurface.js";
import { hiveElevation, layoutHive } from "./hiveGeometry.js";

// WebGL draws the paper, work cells and agent. The transparent glyph atlas
// supplies the text and controls in the same framebuffer.
export function graphics(canvas) {
  const gl = canvas.getContext("webgl2", {
    alpha: false,
    antialias: true,
    powerPreference: "low-power",
  });
  if (!gl || !gl.getContextAttributes()?.depth)
    throw Error("WebGL 2 with a depth buffer is required.");
  const dimensions = gl.getParameter(gl.MAX_VIEWPORT_DIMS);
  const maxSurfaceSize = Math.min(
    gl.getParameter(gl.MAX_TEXTURE_SIZE),
    gl.getParameter(gl.MAX_RENDERBUFFER_SIZE),
    ...dimensions,
  );
  if (!(maxSurfaceSize >= 1024))
    throw Error("A graphics surface of at least 1024 pixels is required.");
  function program(vs, fs) {
    const shader = (type, source) => {
      const sh = gl.createShader(type);
      gl.shaderSource(sh, source);
      gl.compileShader(sh);
      if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS))
        throw Error(gl.getShaderInfoLog(sh));
      return sh;
    };
    const p = gl.createProgram();
    const a = shader(gl.VERTEX_SHADER, vs),
      b = shader(gl.FRAGMENT_SHADER, fs);
    gl.attachShader(p, a);
    gl.attachShader(p, b);
    gl.linkProgram(p);
    if (!gl.getProgramParameter(p, gl.LINK_STATUS))
      throw Error(gl.getProgramInfoLog(p));
    gl.deleteShader(a);
    gl.deleteShader(b);
    return p;
  }
  const quadVS = `#version 300 es
out vec2 uv;
void main(){vec2 p=vec2((gl_VertexID<<1)&2,gl_VertexID&2);uv=p;gl_Position=vec4(2.*p-1.,0.,1.);}`;
  const bg = program(
    quadVS,
    `#version 300 es
precision highp float;in vec2 uv;out vec4 color;uniform vec2 size,center;uniform float night,scale;
float noise(vec2 p){return fract(sin(dot(p,vec2(12.9898,78.233)))*43758.5453);}
void main(){vec2 s=vec2(uv.x,1.-uv.y)*size;vec2 q=(s-center)/max(scale,1.);
float r=length(q*vec2(.82,1.02));float glow=exp(-r*r*.55);
vec3 ink=mix(vec3(.965,.953,.928),vec3(.055,.052,.056),night);
ink+=mix(vec3(-.022,-.022,-.020),vec3(.050,.047,.054),night)*glow;
ink+=(noise(floor(s*1.7))-.5)*mix(.014,.018,night);
color=vec4(ink,1.);}`,
  );
  const blit = program(quadVS, markCompositor);
  const compositor = uniforms(blit, ["canvasSize", "markBox", "markLift", "oldPage", "deckBox", "oldBox", "oldCanvasHeight", "deckPhase", "deckDirection", "railGeometry", "railPages", "railInk"]);
  function atlas() {
    const texture = gl.createTexture();
    gl.bindTexture(gl.TEXTURE_2D, texture);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    return texture;
  }
  let tex = atlas(), oldTex = null, oldBox, oldCanvasHeight, paintedHeight, railFrom, paintedCursor, paintedDeck, turnAt = 0, direction = 0;
  let entrySerial, entering = false;
  function finishTurn() {
    entering = false;
    if (oldTex) gl.deleteTexture(oldTex);
    oldTex = null;
    oldBox = undefined;
    railFrom = undefined;
  }
  function uniforms(p, names) {
    return Object.fromEntries(
      names.map((n) => [n, gl.getUniformLocation(p, n)]),
    );
  }
  const bgU = uniforms(bg, ["size", "center", "scale", "night"]);
  const surface = hiveSurface(gl, program);
  const agentMark = program(
    quadVS,
    `#version 300 es
precision highp float;
in vec2 uv; out vec4 color;
uniform vec2 size,center; uniform float scale,clock,night,kind;
vec2 rotate(vec2 p,float a){float c=cos(a),s=sin(a);return vec2(c*p.x+s*p.y,-s*p.x+c*p.y);}
float ellipse(vec2 p,vec2 r,float tilt){return (length(rotate(p,tilt)/r)-1.)*min(r.x,r.y);}
float line(vec2 p,vec2 a,vec2 b){vec2 e=b-a; return length(p-a-e*clamp(dot(p-a,e)/dot(e,e),0.,1.));}
float cover(float d,float aa){return 1.-smoothstep(-aa,aa,d);}
void main(){
 vec2 p=(vec2(uv.x,1.-uv.y)*size-center)/scale;p.y=-p.y;
 if(any(greaterThan(abs(p),vec2(.85,.74)))) discard;
 float aa=.75/scale;
 vec3 ink=mix(vec3(.145,.135,.125),vec3(.89,.86,.80),night);
 vec3 band=mix(vec3(.73,.66,.53),vec3(.38,.34,.28),night);
 vec3 wing=mix(vec3(.34,.32,.29),vec3(.81,.80,.74),night);
 // Filled dabs, two transparent wings, curved abdominal bands and six legs.
 vec2 q=p+vec2(.02,.12);
 vec2 body=rotate(q-vec2(-.32,-.015),.19);
 float abdomen=ellipse(q-vec2(-.32,-.015),vec2(.365,.166),.19);
 float thorax=ellipse(q-vec2(.042,.115),vec2(.182,.167),-.10);
 float fur=.008*sin(19.*atan(q.y-.115,q.x-.042))+.004*cos(31.*atan(q.y-.115,q.x-.042));
 float head=ellipse(q-vec2(.263,.19),vec2(.118,.108),-.26);
 float silhouette=min(abdomen,min(thorax+fur,head));
 float wings=min(ellipse(q-vec2(-.235,.46),vec2(.37,.085),2.52),ellipse(q-vec2(-.157,.40),vec2(.29,.10),2.25));
 float pen=1.;
 for(int j=0;j<6;j++){
   float k=float(j%3),farSide=j>=3?.76:1.;
   vec2 a=vec2(-.06+.10*k,.025);
   vec2 b=a+vec2(-.09+.055*k,-.16*farSide);
   vec2 c=a+vec2(-.21+.18*k,-.29*farSide);
   pen=min(pen,min(line(q,a,b),line(q,b,c))-.016);
 }
 for(int j=0;j<2;j++){
   float v=float(j);vec2 a=vec2(.31,.258),b=vec2(.405,.345+.034*v),c=vec2(.51,.328+.06*v);
   pen=min(pen,min(line(q,a,b),line(q,b,c))-.014);
 }
 float hatch=cover(abs(fract((body.x+.40+.032*cos(body.y*12.))/.145)-.48)*.145-.024,aa)*cover(abdomen,aa);
 float alphaBody=cover(min(silhouette,pen),aa),alphaWing=.38*cover(wings,aa);
 float alpha=alphaBody+alphaWing*(1.-alphaBody);
 vec3 beeColor=(mix(ink,band,hatch)*alphaBody+wing*alphaWing*(1.-alphaBody))/max(alpha,.001);
 if(kind<.001){color=vec4(beeColor,alpha);return;}
 // The ring indicates activity only. Its gaps avoid suggesting a percentage.
 float phi=atan(p.y,p.x);
 bool attention=kind>1.5;
 float start=attention?.66:clock*1.7;
 float arc=smoothstep(.25,.42,1.-cos(phi-start));
 float stroke=cover(abs(length(p)-.37)-.051,aa);
 float ringAlpha=stroke*arc;
 vec3 ring=attention?mix(vec3(.55,.24,.17),vec3(.92,.60,.47),night):ink;
 float amount=clamp(kind,0.,1.);
 float a=mix(alpha,ringAlpha,amount);
 color=vec4(mix(beeColor*alpha,ring*ringAlpha,amount)/max(a,.001),a);
}`,
  );
  const markU = uniforms(agentMark, [
    "size",
    "center",
    "scale",
    "night",
    "clock",
    "kind",
  ]);
  let glyphs = null,
    frame = 0,
    changed = true,
    previousLayout = null,
    previousTerrain = null,
    start = 0;
  const reduced = matchMedia("(prefers-reduced-motion: reduce)");
  let state,
    highlighted = 0;
  let markLift = 0;
  const stopMark = sporadicMark(
    (amount) => {
      markLift = amount;
      repaint();
    },
    () => !!state?.productMark && !state.activity,
  );
  let agentStarted = 0, swarmTile, lastSwarmPaint = -Infinity;
  function paint(now) {
    frame = 0;
    if (!state || document.hidden) return;
    const { width: w, height: h, terrain, night, angle } = state;
    const { centerX: x, centerY: y } = state.camera;
    gl.viewport(0, 0, canvas.width, canvas.height);
    gl.disable(gl.DEPTH_TEST);
    gl.disable(gl.BLEND);
    gl.useProgram(bg);
    gl.uniform2f(bgU.size, w, h);
    gl.uniform2f(bgU.center, x, y);
    gl.uniform1f(bgU.scale, Math.min(w, h) * 0.62);
    gl.uniform1f(bgU.night, night ? 1 : 0);
    gl.drawArrays(gl.TRIANGLES, 0, 3);
    gl.enable(gl.BLEND);
    gl.blendFunc(gl.SRC_ALPHA, gl.ONE_MINUS_SRC_ALPHA);
    let transition = false;
    if (terrain.length) {
      const rect = state.hiveBounds ?? { x: 0, y: 0, w, h };
      const sx = canvas.width / w,
        sy = canvas.height / h;
      gl.enable(gl.SCISSOR_TEST);
      gl.scissor(
        Math.floor(rect.x * sx),
        Math.floor((h - rect.y - rect.h) * sy),
        Math.ceil(rect.w * sx),
        Math.ceil(rect.h * sy),
      );
      gl.clear(gl.DEPTH_BUFFER_BIT);
      gl.enable(gl.DEPTH_TEST);
      gl.depthFunc(gl.LEQUAL);
      gl.enable(gl.POLYGON_OFFSET_FILL);
      gl.polygonOffset(1, 1);
      // Time navigation reuses the same comb. Its outlines and work cells
      // should already be legible on the first frame of the selected period.
      const progress = state.hive || reduced.matches ? 1 : Math.min(1, (now - start) / 350);
      surface.draw(
        state.camera,
        angle,
        state.elevation ?? hiveElevation,
        rect,
        state,
        Math.max(0, progress),
        highlighted,
      );
      gl.disable(gl.SCISSOR_TEST);
      transition = progress < 1;
      gl.disable(gl.POLYGON_OFFSET_FILL);
      gl.disable(gl.DEPTH_TEST);
      gl.bindVertexArray(null);
    }
    if (state.activity !== 0) {
      gl.useProgram(agentMark);
      gl.uniform2f(markU.size, w, h);
      gl.uniform2f(markU.center, state.agentX, 31);
      gl.uniform1f(markU.scale, 23);
      gl.uniform1f(markU.night, night ? 1 : 0);
      const elapsed = Math.max(0, now - agentStarted);
      const pose =
        state.activity === 1 && !reduced.matches
          ? Math.max(0, Math.min(1, (elapsed - 1200) / 500))
          : state.activity;
      gl.uniform1f(markU.kind, pose);
      gl.uniform1f(markU.clock, reduced.matches ? 0 : now / 1000);
      gl.drawArrays(gl.TRIANGLES, 0, 3);
    }
    gl.useProgram(blit);
    const mark = state.productMark;
    gl.uniform2f(compositor.canvasSize, w, h);
    gl.uniform3f(
      compositor.markBox,
      mark?.x ?? 0,
      mark?.y ?? 0,
      mark?.size ?? 0,
    );
    gl.uniform1f(compositor.markLift, state.activity ? 0 : markLift);
    gl.activeTexture(gl.TEXTURE0);
    if (changed && glyphs) {
      const deck = state.deck;
      const turn = !reduced.matches && turnDirection(paintedDeck, deck);
      const entry = deck?.entry;
      const arrived = entry && entry.serial !== entrySerial;
      if (arrived) entrySerial = entry.serial;
      if (arrived && !reduced.matches && now - entry.at < 550) {
        finishTurn();
        const source = entry.take();
        const compatible = source && source.night === night && source.image.width === canvas.width && source.image.height === canvas.height;
        oldTex = atlas();
        if (compatible) {
          gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, source.image);
        } else {
          gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, 1, 1, 0, gl.RGBA, gl.UNSIGNED_BYTE, new Uint8Array(4));
        }
        oldBox = compatible ? source.box : deck.box;
        oldCanvasHeight = h;
        railFrom = compatible ? source.cursor : (deck.rail?.active ?? 0) - entry.direction;
        direction = entry.direction;
        turnAt = now;
        entering = true;
      } else if (turn || (!reduced.matches && revealsRevision(paintedDeck, deck))) {
        // During a turn only, keep the last uploaded sheet on the GPU.
        // A quick second turn can reuse the oldest texture for the new page.
        entering = false;
        const nextTex = oldTex ?? atlas();
        oldTex = tex;
        tex = nextTex;
        turnAt = now;
        oldBox = paintedDeck.box;
        oldCanvasHeight = paintedHeight;
        // A single-stop source has no painted indicator. Its first forward
        // turn still brings the destination dot in from the adjacent slot.
        railFrom = paintedCursor ?? (turn && deck.rail ? deck.rail.active - turn : undefined);
        direction = turn || 0;
      } else if (!deck || deck.suspended || (!entering && !sameDeck(paintedDeck, deck, !!oldTex))) finishTurn();
      paintedDeck = deck;
      paintedHeight = h;
      gl.bindTexture(gl.TEXTURE_2D, tex);
      gl.pixelStorei(gl.UNPACK_PREMULTIPLY_ALPHA_WEBGL, false);
      gl.texImage2D(
        gl.TEXTURE_2D,
        0,
        gl.RGBA,
        gl.RGBA,
        gl.UNSIGNED_BYTE,
        glyphs,
      );
      changed = false;
      lastSwarmPaint = -Infinity;
    }
    const progress = state.deck?.progress;
    if (progress && (lastSwarmPaint === -Infinity || (progress.state === "loading" && !reduced.matches && now - lastSwarmPaint >= 32))) {
      swarmTile ??= progressTile();
      const point = swarmTile.paint(progress, state.deck.box,
        canvas.width / w, canvas.height / h, night, now, reduced.matches);
      if (point) {
        gl.bindTexture(gl.TEXTURE_2D, tex);
        gl.texSubImage2D(gl.TEXTURE_2D, 0, point.x, point.y, gl.RGBA, gl.UNSIGNED_BYTE, swarmTile.image);
      }
      lastSwarmPaint = now;
    } else if (!progress) swarmTile = undefined;
    let phase = -1;
    if (oldTex && !reduced.matches && now - turnAt < deckDuration) {
      phase = Math.min(1, Math.max(0, (now - turnAt) / deckDuration));
      const box = state.deck.box;
      gl.uniform4f(compositor.deckBox, box.x, box.y, box.w, box.h);
      gl.uniform4f(compositor.oldBox, oldBox.x, oldBox.y, oldBox.w, oldBox.h);
      gl.uniform1f(compositor.oldCanvasHeight, oldCanvasHeight);
      transition = true;
    } else finishTurn();
    const rail = state.deck?.rail;
    if (rail) {
      // The same eased clock carries the previous group out of the center
      // and brings the requested one into it. Rendering a still needs no RAF.
      const t = phase >= 0 && direction && railFrom !== undefined ? phase * phase * (3 - 2 * phase) : 1;
      const from = railFrom ?? rail.active;
      const cursor = from + (rail.active - from) * t;
      paintedCursor = cursor;
      const rgb = parseInt(rail.ink.slice(1), 16);
      gl.uniform3f(compositor.railInk, (rgb >> 16) / 255, ((rgb >> 8) & 255) / 255, (rgb & 255) / 255);
      gl.uniform4f(compositor.railGeometry, rail.x, rail.y, rail.step, rail.neighbors);
      gl.uniform2f(compositor.railPages, cursor, rail.count);
    } else {
      paintedCursor = undefined;
      gl.uniform4f(compositor.railGeometry, 0, 0, 0, 0);
    }
    gl.uniform1f(compositor.deckPhase, phase);
    gl.uniform1f(compositor.deckDirection, direction);
    gl.activeTexture(gl.TEXTURE1);
    gl.bindTexture(gl.TEXTURE_2D, oldTex ?? tex);
    gl.uniform1i(compositor.oldPage, 1);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, tex);
    gl.drawArrays(gl.TRIANGLES, 0, 3);
    if (transition || (!reduced.matches && (state.activity === 1 || progress?.state === "loading")))
      frame = requestAnimationFrame(paint);
  }
  function repaint() {
    if (!frame) frame = requestAnimationFrame(paint);
  }
  function visibilityChanged() {
    if (document.hidden) {
      paintedDeck = undefined;
      finishTurn();
    } else repaint();
  }
  document.addEventListener("visibilitychange", visibilityChanged);
  function motionChanged() {
    lastSwarmPaint = -Infinity;
    repaint();
  }
  reduced.addEventListener("change", motionChanged);
  return {
    maxSurfaceSize,
    isDeckTurning() {
      if (!state?.deck || state.deck.suspended || reduced.matches) return false;
      return !!turnDirection(paintedDeck, state.deck) || revealsRevision(paintedDeck, state.deck) ||
        (!!oldTex && sameDeck(paintedDeck, state.deck, true) && performance.now() - turnAt < deckDuration);
    },
    highlightHive(groupIndex) {
      if (highlighted === groupIndex) return;
      highlighted = groupIndex;
      repaint();
    },
    moveHive(camera, angle, elevation) {
      if (!state) return;
      state = { ...state, camera, angle, elevation };
      repaint();
    },
    draw(next, glyphCanvas) {
      // Dismissing a software keyboard can resize the visual viewport while
      // an explicit turn is underway. The old texture keeps its own CSS height.
      const resizingTurn = state && next.height !== state.height && next.deck?.trail?.turn?.allowLayoutChange &&
        !reduced.matches && (turnDirection(paintedDeck, next.deck) || (oldTex && sameDeck(paintedDeck, next.deck, true)));
      if (state && (next.width !== state.width || next.night !== state.night || (next.height !== state.height && !resizingTurn))) {
        paintedDeck = undefined;
        finishTurn();
      }
      if (next.activity !== state?.activity) agentStarted = performance.now();
      state = next;
      glyphs = glyphCanvas;
      changed = true;
      if (
        next.hive !== previousLayout ||
        (!next.hive && next.terrain !== previousTerrain)
      ) {
        highlighted = 0;
        const sameMesh = next.hive && next.hive.tiles === previousLayout?.tiles;
        previousLayout = next.hive;
        previousTerrain = next.terrain;
        if (!sameMesh) {
          surface.upload(next.hive ?? layoutHive(next.terrain));
          start = performance.now();
        }
      }
      repaint();
    },
    dispose() {
      stopMark();
      cancelAnimationFrame(frame);
      document.removeEventListener("visibilitychange", visibilityChanged);
      reduced.removeEventListener("change", motionChanged);
      for (const p of [bg, blit, agentMark]) gl.deleteProgram(p);
      surface.dispose();
      finishTurn();
      gl.deleteTexture(tex);
    },
  };
}
