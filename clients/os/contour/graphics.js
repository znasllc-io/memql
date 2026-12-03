// The same WebGL 2 contour shaders and perspective relief mesh as the approved study.
// Only the compositor's texture contains glyphs. The terrain has its own camera and depth buffer.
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
precision highp float;in vec2 uv;out vec4 color;uniform vec2 size,center;uniform float night,kind,clock,scale;
float noise(vec2 p){return fract(sin(dot(p,vec2(12.9898,78.233)))*43758.5453);}
void main(){vec2 s=vec2(uv.x,1.-uv.y)*size;vec2 q=(s-center)/max(scale,1.);
float r=length(q*vec2(.82,1.02));float glow=exp(-r*r*.55);
vec3 ink=mix(vec3(.965,.953,.928),vec3(.055,.052,.056),night);
ink+=mix(vec3(-.022,-.022,-.020),vec3(.050,.047,.054),night)*glow;
ink+=(noise(floor(s*1.7))-.5)*mix(.014,.018,night);
color=vec4(ink,1.);}`,
  );
  const mesh = program(
    `#version 300 es
precision highp float;layout(location=0) in vec2 params;
uniform vec2 size,center;uniform float clock,scale,kind,night,variant,opacity;
out float depth;out float band;out float lobe;out float shimmer;
const float PI=3.14159265;
mat2 rot(float a){return mat2(cos(a),sin(a),-sin(a),cos(a));}
void main(){
 float t=params.x*2.*PI,s=params.y;vec3 p;float a;float v=s*2.*PI;
 if(kind<.5){
  // A bundle of closed filaments wrapped around a trefoil centerline.
  float tilt=.15*sin(clock*.09)+.18*variant;
  float k=t+.12*sin(v+clock*.08);float w=.245*(1.+.32*sin(2.*k+v));
  float R=1.+.31*cos(3.*k+.16*sin(clock*.11));
  vec3 c=vec3(R*cos(2.*k),R*sin(2.*k),.59*sin(3.*k));
  vec3 tangent=normalize(vec3(-2.*R*sin(2.*k)-.93*sin(3.*k)*cos(2.*k),2.*R*cos(2.*k)-.93*sin(3.*k)*sin(2.*k),1.77*cos(3.*k)));
  vec3 n=normalize(cross(tangent,vec3(0.,0.,1.))), b=cross(tangent,n);
  p=c+w*(cos(v+k*1.1)*n+sin(v+k*1.1)*b);
  p.xz=rot(-.56+tilt)*p.xz;p.yz=rot(.92+.07*cos(clock*.12))*p.yz;p.xy=rot(-.26)*p.xy;
  float persp=3.9/(3.9-.26*p.z);p.xy*=persp;depth=p.z;band=.5+.5*cos(v+k*1.1);lobe=.5+.5*sin(k+.5*v+.3);
 }else{
  // A flat set of nested contour lines, bent by a slowly moving vector field.
  float f=.24+.78*s;float wave=.13*sin(3.*t+.9*f+clock*.12)+.055*cos(5.*t-1.8*f)+.065*sin(2.*t-clock*.09);
  float radial=f*(1.+wave);vec2 xy=vec2(1.22*radial*cos(t),.93*radial*sin(t));
  xy+=vec2(.42*sin(2.9*f+.8)+.22*(1.-f)*cos(t),.21*sin(4.*f+1.4));
  xy=rot(-.56+.09*variant)*xy;p=vec3(xy,0.);depth=.7*cos(t+v*.5);band=s;lobe=.5+.5*cos(t*.8+v*.3);
 }
 shimmer=.6+.4*cos(2.*t-v);vec2 screen=center+p.xy*scale;
 gl_Position=vec4(screen.x/size.x*2.-1.,1.-2.*screen.y/size.y,-.15*depth,1.);
}`,
    `#version 300 es
precision highp float;in float depth,band,lobe,shimmer;out vec4 color;uniform float night,kind,opacity;
void main(){float d=clamp(.48+.48*depth,0.,1.);
vec3 dark=mix(vec3(.35,.34,.38),vec3(.84,.81,.73),smoothstep(.12,.95,lobe));
dark=mix(dark,vec3(.78,.82,1.),.48*(1.-lobe)*band);
vec3 light=mix(vec3(.13,.11,.12),vec3(.31,.29,.30),lobe);
float a=kind<.5?(.13+.56*d)*(.44+.56*band):(.44+.36*band)*(.65+.35*shimmer);
color=vec4(mix(light,dark,night),a*opacity);}`,
  );
  const blit = program(
    quadVS,
    `#version 300 es
precision mediump float;in vec2 uv;out vec4 c;uniform sampler2D tex;void main(){c=texture(tex,vec2(uv.x,1.-uv.y));}`,
  );
  const tracks = 72,
    samples = 330,
    coords = [];
  for (let i = 0; i < tracks; i++) {
    for (let j = 0; j <= samples; j++) {
      coords.push(j / samples, i / (tracks - 1));
    }
  }
  const buf = gl.createBuffer(),
    vao = gl.createVertexArray();
  gl.bindVertexArray(vao);
  gl.bindBuffer(gl.ARRAY_BUFFER, buf);
  gl.bufferData(gl.ARRAY_BUFFER, new Float32Array(coords), gl.STATIC_DRAW);
  gl.enableVertexAttribArray(0);
  gl.vertexAttribPointer(0, 2, gl.FLOAT, false, 0, 0);
  gl.bindVertexArray(null);
  const tex = gl.createTexture();
  gl.bindTexture(gl.TEXTURE_2D, tex);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
  gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
  function uniforms(p) {
    return Object.fromEntries(
      [
        "size",
        "center",
        "scale",
        "night",
        "clock",
        "kind",
        "variant",
        "opacity",
      ].map((n) => [n, gl.getUniformLocation(p, n)]),
    );
  }
  const bgU = uniforms(bg),
    meshU = uniforms(mesh);
  const histGPU = program(
    `#version 300 es
layout(location=0) in vec3 position;layout(location=1) in vec4 tint;uniform vec2 canvasSize,origin;uniform float scale,az,el,night,enter;out vec4 color;
void main(){float x=cos(az)*position.x+sin(az)*position.z;float z=-sin(az)*position.x+cos(az)*position.z;float y=cos(el)*position.y-sin(el)*z;float d=sin(el)*position.y+cos(el)*z;float f=4.8/(4.8-.37*d);
vec2 px=origin+vec2(x,-y)*scale*f*enter;gl_Position=vec4(2.*px.x/canvasSize.x-1.,1.-2.*px.y/canvasSize.y,-d*.23,1.);
color=tint;}`,
    `#version 300 es
precision highp float;in vec4 color;uniform float opacity;out vec4 outColor;void main(){outColor=vec4(color.rgb,color.a*opacity);}`,
  );
  const hLoc = Object.fromEntries(
    ["canvasSize", "origin", "scale", "az", "el", "enter", "opacity"].map(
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
  let histBuckets = [],
    histRanges = [],
    dark = false;
  function historyGeometry() {
    const tris = [],
      lines = [],
      lines2 = [];
    const rgba = (a, b, alpha = 1) => [...(dark ? b : a), alpha];
    const faint = rgba([0.34, 0.31, 0.29], [0.69, 0.65, 0.6], 0.19);
    const colors = [
      rgba([0.31, 0.29, 0.27], [0.82, 0.79, 0.75]),
      rgba([0.28, 0.31, 0.53], [0.6, 0.65, 0.9]),
      rgba([0.66, 0.22, 0.12], [0.96, 0.55, 0.38]),
    ];
    const vert = (a, p, col) => a.push(...p, ...col),
      segment = (a, b, col, arr = lines) => {
        vert(arr, a, col);
        vert(arr, b, col);
      },
      triangle = (a, b, c, color) => {
        vert(tris, a, color);
        vert(tris, b, color);
        vert(tris, c, color);
      };
    const ring = (fn, col, count = 90, arr = lines) => {
      let prev = fn(0);
      for (let k = 1; k <= count; k++) {
        const q = fn((2 * Math.PI * k) / count);
        segment(prev, q, col, arr);
        prev = q;
      }
    };
    const add = (p, a, b, c) => [p[0] + a, p[1] + b, p[2] + c];
    const sphere = (p, r, col, shape = 0) => {
      const lat = shape === 2 ? 2 : 9,
        lon = shape === 2 ? 4 : 16;
      const pt = (i, j) => {
        const t = (Math.PI * i) / lat,
          a = (2 * Math.PI * j) / lon;
        return add(
          p,
          r * Math.sin(t) * Math.cos(a),
          r * Math.cos(t),
          r * Math.sin(t) * Math.sin(a),
        );
      };
      for (let i = 0; i < lat; i++)
        for (let j = 0; j < lon; j++) {
          const shade =
            0.78 +
            0.22 *
              Math.max(
                0,
                Math.cos((Math.PI * (i + 0.5)) / lat) +
                  0.3 * Math.sin((j / lon) * 2 * Math.PI),
              );
          const co = [col[0] * shade, col[1] * shade, col[2] * shade, 1],
            a = pt(i, j),
            b = pt(i + 1, j),
            d = pt(i, j + 1),
            e = pt(i + 1, j + 1);
          triangle(a, b, d, co);
          triangle(b, e, d, co);
        }
    };
    const items = histBuckets,
      n = items.length,
      max = Math.max(...items.map((b) => b.weight), 1);
    {
      // Each interval is an independently selectable raised topographic landform.
      // Closely spaced elevation curves and a shaded surface expose the same volume.
      const span = n === 1 ? 0 : 2.05,
        step = n > 1 ? span / (n - 1) : 1,
        width = Math.min(0.66, Math.max(0.135, step * 0.53)),
        depth = n === 1 ? 0.76 : 0.5;
      for (let i = 0; i < n; i++) {
        const item = items[i],
          x = n === 1 ? 0 : -span / 2 + step * i,
          z = n === 1 ? 0 : 0.28 * Math.sin(i * 1.7 + 0.3);
        const height = 0.18 + 0.34 * Math.sqrt(item.weight / max),
          col = colors[item.status],
          phase = i * 1.48 + 0.7;
        const point = (r, t) => {
          const wave =
            1 +
            0.12 * Math.sin(3 * t + phase + r * 0.8) +
            0.047 * Math.cos(5 * t - phase);
          return [
            x + width * (r * wave * Math.cos(t) + 0.13 * (1 - r)),
            -0.16 +
              height * Math.pow(1 - r, 0.68) +
              0.035 * (1 - r) * Math.sin(2 * t + phase) * r,
            z + depth * (r * wave * Math.sin(t) + 0.17 * (1 - r)),
          ];
        };
        for (let k = 0; k < 29; k++) {
          const r = k / 29,
            r2 = (k + 1) / 29;
          for (let j = 0; j < 64; j++) {
            const t = (2 * Math.PI * j) / 64,
              t2 = (2 * Math.PI * (j + 1)) / 64,
              a = point(r, t),
              b = point(r2, t),
              d = point(r, t2),
              e = point(r2, t2);
            const op = dark ? 0.73 : 0.27,
              fade =
                op *
                (0.62 + 0.38 * (1 - r)) *
                (0.75 + 0.25 * Math.cos(t + 0.8));
            const paper = dark ? [0.13, 0.12, 0.13] : [0.94, 0.92, 0.87],
              surface = paper
                .map((v, ii) => v * (1 - fade) + col[ii] * fade)
                .concat(1);
            triangle(a, b, d, surface);
            triangle(b, e, d, surface);
          }
        }
        for (let k = 1; k <= 26; k++) {
          const r = k / 26,
            alpha = k % 5 === 0 ? 0.9 : 0.64;
          ring(
            (t) => {
              const p = point(r, t);
              p[1] += 0.003;
              return p;
            },
            [...col.slice(0, 3), alpha],
            80,
            lines2,
          );
        }
        if (item.status === 1 || item.status === 2) {
          const summit = point(0, 0);
          if (item.status === 2) {
            const q = add(summit, 0, 0.06, 0);
            segment(summit, q, col, lines2);
            sphere(q, 0.018, col, 2);
          } else
            ring(
              (t) =>
                add(summit, 0.044 * Math.cos(t), 0.013, 0.044 * Math.sin(t)),
              col,
              36,
              lines2,
            );
        }
      }
      for (let k = 0; k < 6; k++) {
        const z = -0.8 + k * 0.31;
        segment([-1.46, -0.19, z], [1.46, -0.19, z], faint);
      }
      for (let k = 0; k < 19; k++) {
        const x = -1.44 + k * 0.16;
        segment([x, -0.19, -0.81], [x, -0.19, 0.76], faint);
      }
    }
    const all = new Float32Array([...tris, ...lines, ...lines2]);
    gl.bindBuffer(gl.ARRAY_BUFFER, histSurface.buffer);
    gl.bufferData(gl.ARRAY_BUFFER, all, gl.STATIC_DRAW);
    histRanges = [
      [gl.TRIANGLES, 0, tris.length / 7],
      [gl.LINES, tris.length / 7, lines.length / 7],
      [gl.LINES, (tris.length + lines.length) / 7, lines2.length / 7],
    ];
  }
  function drawHistorySurface(
    surface,
    ranges,
    camera,
    zoom,
    opacity,
    offsetX = 0,
    offsetY = 0,
  ) {
    gl.bindVertexArray(surface.vao);
    gl.uniform2f(hLoc.origin, camera.cx + offsetX, camera.cy + offsetY);
    gl.uniform1f(hLoc.scale, camera.scale);
    gl.uniform1f(hLoc.az, camera.az);
    gl.uniform1f(hLoc.el, camera.el);
    gl.uniform1f(hLoc.enter, zoom);
    gl.uniform1f(hLoc.opacity, opacity);
    gl.clear(gl.DEPTH_BUFFER_BIT);
    for (const [mode, off, count] of ranges) {
      if (count) gl.drawArrays(mode, off, count);
    }
  }
  const brush = program(
    quadVS,
    `#version 300 es
precision highp float;in vec2 uv;out vec4 color;
uniform vec2 size;uniform vec2 center;uniform float scale,clock,night,kind;
float curve(float t){return .17*sin(t*2.9+.35)+.035*sin(t*7.3);}
void main(){vec2 p=(vec2(uv.x,1.-uv.y)*size-center)/scale;
float x=p.x,t=clamp((x+1.)*.5,0.,1.);
float taper=pow(max(0.,sin(t*3.1415926)),.7);
float alive=sin(clock*1.6)*.018*(kind>.5?1.:.20);
float y=p.y-curve(x)-alive*taper;
float width=(.06+.09*taper+.028*sin(3.*x-.7))*taper;
float fiber=.76+.24*sin(226.*y+12.*x+sin(17.*x));
float a=(1.-smoothstep(width,width+.03,abs(y)))*step(abs(x),1.)*fiber;
vec3 ink=mix(vec3(.16,.14,.15),vec3(.85,.82,.76),night);
if(kind>1.5)ink=mix(vec3(.67,.22,.12),vec3(.96,.55,.38),night);
else if(kind>.5)ink=mix(vec3(.30,.30,.53),vec3(.65,.68,.90),night);
color=vec4(ink,a);}`,
  );
  const brushU = uniforms(brush);
  let glyphs = null,
    frame = 0,
    changed = true,
    previousKey = "",
    start = 0;
  const reduced = matchMedia("(prefers-reduced-motion: reduce)");
  let state;
  function paint(now) {
    frame = 0;
    if (!state || document.hidden) return;
    const { width: w, height: h, terrain, night, angle, orbit } = state;
    const { centerX: x, centerY: y, scale } = state.camera;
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
      drawHistorySurface(
        histSurface,
        histRanges,
        { cx: x, cy: y, scale, az: angle, el: 0.52 },
        0.86 + 0.14 * Math.max(0, progress),
        1,
      );
      transition = progress < 1;
      gl.disable(gl.POLYGON_OFFSET_FILL);
      gl.disable(gl.DEPTH_TEST);
      gl.bindVertexArray(null);
    } else if (orbit) {
      gl.useProgram(mesh);
      gl.uniform2f(meshU.size, w, h);
      gl.uniform2f(meshU.center, x, y);
      gl.uniform1f(meshU.scale, scale * 0.57);
      gl.uniform1f(meshU.night, night ? 1 : 0);
      gl.uniform1f(meshU.clock, reduced.matches ? 0 : now / 1300);
      gl.uniform1f(meshU.kind, 1);
      gl.uniform1f(meshU.variant, 0);
      gl.uniform1f(meshU.opacity, 0.84);
      gl.bindVertexArray(vao);
      for (let i = 0; i < tracks; i++)
        gl.drawArrays(gl.LINE_STRIP, i * (samples + 1), samples + 1);
      gl.bindVertexArray(null);
    }
    gl.useProgram(brush);
    gl.uniform2f(brushU.size, w, h);
    gl.uniform2f(brushU.center, state.agentX, 31);
    gl.uniform1f(brushU.scale, 16);
    gl.uniform1f(brushU.night, night ? 1 : 0);
    gl.uniform1f(brushU.kind, state.activity);
    gl.uniform1f(brushU.clock, reduced.matches ? 0 : now / 1000);
    gl.drawArrays(gl.TRIANGLES, 0, 3);
    gl.useProgram(blit);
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
    if (transition || ((orbit || state.activity === 1) && !reduced.matches))
      frame = requestAnimationFrame(paint);
  }
  function repaint() {
    if (!frame) frame = requestAnimationFrame(paint);
  }
  document.addEventListener("visibilitychange", repaint);
  reduced.addEventListener("change", repaint);
  return {
    draw(next, glyphCanvas) {
      state = next;
      glyphs = glyphCanvas;
      changed = true;
      dark = next.night;
      const key = JSON.stringify([
        next.key,
        dark,
        next.terrain.map((t) => [t.weight, t.status]),
      ]);
      if (key !== previousKey) {
        previousKey = key;
        histBuckets = next.terrain;
        historyGeometry();
        start = performance.now();
      }
      repaint();
    },
    dispose() {
      cancelAnimationFrame(frame);
      document.removeEventListener("visibilitychange", repaint);
      reduced.removeEventListener("change", repaint);
      for (const p of [bg, mesh, blit, histGPU, brush]) gl.deleteProgram(p);
      for (const b of [buf, histSurface.buffer]) gl.deleteBuffer(b);
      for (const a of [vao, histSurface.vao]) gl.deleteVertexArray(a);
      gl.deleteTexture(tex);
    },
  };
}
