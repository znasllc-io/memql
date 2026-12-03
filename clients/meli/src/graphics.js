import { markCompositor, sporadicMark } from "./markMotion.js";
import { hiveElevation, layoutHive } from "./hiveGeometry.js";

// WebGL draws the paper, work cells and agent. The transparent glyph atlas
// supplies the text and controls in the same framebuffer.
export function graphics(canvas) {
  const gl = canvas.getContext("webgl2", {
    alpha: false,
    antialias: true,
    powerPreference: "low-power",
  });
  if (!gl) throw Error("WebGL 2 is unavailable in this browser.");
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
    gl.attachShader(p, shader(gl.VERTEX_SHADER, vs));
    gl.attachShader(p, shader(gl.FRAGMENT_SHADER, fs));
    gl.linkProgram(p);
    if (!gl.getProgramParameter(p, gl.LINK_STATUS))
      throw Error(gl.getProgramInfoLog(p));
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
  const compositor = uniforms(blit, ["canvasSize", "markBox", "markLift"]);
  const tex = gl.createTexture();
  gl.bindTexture(gl.TEXTURE_2D, tex);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
  function uniforms(p, names) {
    return Object.fromEntries(
      names.map((n) => [n, gl.getUniformLocation(p, n)]),
    );
  }
  const bgU = uniforms(bg, ["size", "center", "scale", "night"]);
  const histGPU = program(
    `#version 300 es
layout(location=0) in vec3 position;layout(location=1) in vec4 tint;uniform vec2 canvasSize,origin;uniform float scale,az,el,lineOffset;out vec4 color;
void main(){float x=cos(az)*position.x+sin(az)*position.z;float z=-sin(az)*position.x+cos(az)*position.z;float y=cos(el)*position.y-sin(el)*z;float d=sin(el)*position.y+cos(el)*z;float f=4.8/(4.8-.37*d);
vec2 px=origin+vec2(x,-y)*scale*f;gl_Position=vec4(2.*px.x/canvasSize.x-1.,1.-2.*px.y/canvasSize.y,-d*.23-lineOffset,1.);
color=tint;}`,
    `#version 300 es
precision highp float;in vec4 color;uniform float opacity;out vec4 outColor;void main(){outColor=vec4(color.rgb,color.a*opacity);}`,
  );
  const hLoc = Object.fromEntries(
    ["canvasSize", "origin", "scale", "az", "el", "lineOffset", "opacity"].map(
      (k) => [k, gl.getUniformLocation(histGPU, k)],
    ),
  );
  function makeHistorySurface() {
    const vao = gl.createVertexArray(),
      buffer = gl.createBuffer();
    gl.bindVertexArray(vao);
    gl.bindBuffer(gl.ARRAY_BUFFER, buffer);
    gl.enableVertexAttribArray(0);
    gl.vertexAttribPointer(0, 3, gl.FLOAT, false, 28, 0);
    gl.enableVertexAttribArray(1);
    gl.vertexAttribPointer(1, 4, gl.FLOAT, false, 28, 12);
    gl.bindVertexArray(null);
    return { vao, buffer };
  }
  const histSurface = makeHistorySurface();
  let histRanges = [];
  function uploadHive(hive, night) {
    const triangles = [],
      outlines = [];
    function triangle(a, b, c, color) {
      triangles.push(...a, ...color, ...b, ...color, ...c, ...color);
    }
    function line(a, b, color) {
      outlines.push(...a, ...color, ...b, ...color);
    }
    const neutral = night ? [0.78, 0.76, 0.7] : [0.22, 0.2, 0.17];
    const paper = night ? [0.18, 0.17, 0.15] : [0.92, 0.89, 0.83];
    const active = night ? [0.69, 0.72, 0.82] : [0.28, 0.32, 0.44];
    const attention = night ? [0.92, 0.6, 0.47] : [0.55, 0.24, 0.17];
    const blend = (a, b, weight) =>
      a.map((v, i) => v * (1 - weight) + b[i] * weight);
    for (const cell of hive.cells) {
      const { top, base, inner, status, center } = cell;
      const tint = status === 2 ? attention : status === 1 ? active : neutral;
      const rim = [...blend(paper, tint, 0.12), 1];
      const floor = [...blend(paper, tint, status === 2 ? 0.31 : 0.1), 1];
      for (let k = 0; k < 6; k++) {
        const next = (k + 1) % 6;
        const wall = [
          ...paper.map(
            (v) => v * (0.76 + 0.16 * Math.cos(k + cell.bucket * 0.25)),
          ),
          1,
        ];
        triangle(top[k], base[k], base[next], wall);
        triangle(top[k], base[next], top[next], wall);
        triangle(top[k], inner[k], inner[next], rim);
        triangle(top[k], inner[next], top[next], rim);
        triangle(center, inner[k], inner[next], floor);
        if ((status !== 2 && status !== -1) || k !== 0)
          line(top[k], top[next], [...tint, 0.86]);
        line(inner[k], inner[next], [...tint, status === 2 ? 0.87 : 0.38]);
      }
      if (status === 0) {
        for (let k = 1; k <= 4; k++)
          line(
            blend(inner[0], inner[2], k / 5),
            blend(inner[5], inner[3], k / 5),
            [...neutral, 0.32],
          );
      } else if (status === 1) {
        line(blend(inner[3], center, 0.28), blend(inner[0], center, 0.28), [
          ...active,
          1,
        ]);
      }
    }
    const data = new Float32Array(triangles.length + outlines.length);
    data.set(triangles);
    data.set(outlines, triangles.length);
    gl.bindBuffer(gl.ARRAY_BUFFER, histSurface.buffer);
    gl.bufferData(gl.ARRAY_BUFFER, data, gl.STATIC_DRAW);
    histRanges = [
      [gl.TRIANGLES, 0, triangles.length / 7],
      [gl.LINES, triangles.length / 7, outlines.length / 7],
    ];
  }

  function drawHive(camera, angle, opacity) {
    gl.bindVertexArray(histSurface.vao);
    gl.uniform2f(hLoc.origin, camera.centerX, camera.centerY);
    gl.uniform1f(hLoc.scale, camera.scale);
    gl.uniform1f(hLoc.az, angle);
    gl.uniform1f(hLoc.el, hiveElevation);
    gl.uniform1f(hLoc.opacity, opacity);
    gl.clear(gl.DEPTH_BUFFER_BIT);
    for (const [mode, offset, count] of histRanges) {
      // Lift the ink a fraction of the cell depth so all strokes remain
      // visible on the uneven floor without showing through adjacent cells.
      gl.uniform1f(hLoc.lineOffset, mode === gl.LINES ? 0.003 : 0);
      if (count) gl.drawArrays(mode, offset, count);
    }
  }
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
    previousKey = "",
    start = 0;
  const reduced = matchMedia("(prefers-reduced-motion: reduce)");
  let state;
  let markLift = 0;
  const stopMark = sporadicMark((amount) => {
    markLift = amount;
    repaint();
  }, () => !!state?.productMark && !state.activity);
  let agentStarted = 0;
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
      gl.useProgram(histGPU);
      gl.uniform2f(hLoc.canvasSize, w, h);
      gl.enable(gl.DEPTH_TEST);
      gl.depthFunc(gl.LEQUAL);
      gl.enable(gl.POLYGON_OFFSET_FILL);
      gl.polygonOffset(1, 1);
      const progress = reduced.matches ? 1 : Math.min(1, (now - start) / 350);
      drawHive(state.camera, angle, Math.max(0, progress));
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
    gl.uniform3f(compositor.markBox, mark?.x ?? 0, mark?.y ?? 0, mark?.size ?? 0);
    gl.uniform1f(compositor.markLift, state.activity ? 0 : markLift);
    gl.bindTexture(gl.TEXTURE_2D, tex);
    if (changed && glyphs) {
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
    }
    gl.drawArrays(gl.TRIANGLES, 0, 3);
    if (transition || (state.activity === 1 && !reduced.matches))
      frame = requestAnimationFrame(paint);
  }
  function repaint() {
    if (!frame) frame = requestAnimationFrame(paint);
  }
  document.addEventListener("visibilitychange", repaint);
  reduced.addEventListener("change", repaint);
  return {
    draw(next, glyphCanvas) {
      if (next.activity !== state?.activity) agentStarted = performance.now();
      state = next;
      glyphs = glyphCanvas;
      changed = true;
      const key = JSON.stringify([next.key, next.night, next.terrain]);
      if (key !== previousKey) {
        previousKey = key;
        uploadHive(next.hive ?? layoutHive(next.terrain), next.night);
        start = performance.now();
      }
      repaint();
    },
    dispose() {
      stopMark();
      cancelAnimationFrame(frame);
      document.removeEventListener("visibilitychange", repaint);
      reduced.removeEventListener("change", repaint);
      for (const p of [bg, blit, histGPU, agentMark]) gl.deleteProgram(p);
      gl.deleteBuffer(histSurface.buffer);
      gl.deleteVertexArray(histSurface.vao);
      gl.deleteTexture(tex);
    },
  };
}
