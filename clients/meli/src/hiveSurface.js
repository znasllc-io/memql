// Shared topology is uploaded once. Each work cell contributes eight floats,
// irrespective of how many walls, rings and strokes are visible at this zoom.
import { hiveProjection, projectedBounds } from "./hiveGeometry.js";

const vertexShader = `#version 300 es
layout(location=0) in vec3 localVertex;
layout(location=1) in vec3 stroke;
layout(location=2) in vec4 cell;
layout(location=3) in vec4 identity;
uniform vec2 size, origin;
uniform vec4 rotation;
uniform float scale, night, bias, highlighted;
out vec4 color;
void main(){
  float status=identity.x, face=stroke.x, side=stroke.y, mask=stroke.z;
  vec2 p=cell.xy + localVertex.xy*cell.z;
  float relief=min(1.,cell.z*18.);
  float z=localVertex.z<0.?-.11*relief:cell.w-localVertex.z*.06*relief;
  vec3 v=vec3(p.x+.065*p.y+.026*sin(4.*p.y),p.y+.035*sin(4.*p.x)-.07*p.x,z+.21*cos(1.7*p.x)+.06*sin(2.9*p.y));
  float x=rotation.x*v.x+rotation.y*v.z, zz=-rotation.y*v.x+rotation.x*v.z;
  float y=rotation.z*v.y-rotation.w*zz, d=rotation.w*v.y+rotation.z*zz;
  vec2 px=origin+vec2(x,-y)*scale*4.8/(4.8-.37*d);
  gl_Position=vec4(2.*px.x/size.x-1.,1.-2.*px.y/size.y,-d*.23-bias,1.);
  vec3 neutral=mix(vec3(.22,.20,.17),vec3(.78,.76,.70),night);
  vec3 paper=mix(vec3(.92,.89,.83),vec3(.18,.17,.15),night);
  vec3 ink=status==3.?mix(vec3(.22,.39,.35),vec3(.57,.78,.68),night):status==2.?mix(vec3(.55,.24,.17),vec3(.92,.60,.47),night):
    status==1.?mix(vec3(.28,.32,.44),vec3(.69,.72,.82),night):neutral;
  if(face==8.) {color=vec4(neutral,mix(.32,.38,night));return;}
  if(face<.5)color=vec4(paper*(.76+.16*cos(side+identity.y*.25)),1.);
  else if(face<1.5)color=vec4(mix(paper,ink,.12),1.);
  else if(face<2.5)color=vec4(mix(paper,ink,status==2.?.31:status==3.?.21:.1),1.);
  else color=vec4(ink,face<3.5?.86:face<4.5?(status==2.?.87:.38):face<5.5?.32:face<6.5?1.:.62);
  bool border=(face==1. || face==3.) && ((int(identity.w) >> int(side)) & 1)==1;
  if(border) {color.rgb=mix(color.rgb,neutral,.41);color.a=1.;}
  if(highlighted>0. && highlighted==identity.z) {
    vec3 accent=mix(vec3(.15,.33,.53),vec3(.60,.78,.94),night);
    color.rgb=mix(color.rgb,accent,face<2.5?.43:.70);
    if(face>=3.)color.a=max(color.a,.77);
  }
  if((mask==1. && status!=0.) || (mask==2. && status!=1.) || (mask==3. && !border && (status==2. || status<0.)) || (mask==4. && status!=3.))color.a=0.;
}`;
const fragmentShader = `#version 300 es
precision mediump float;
in vec4 color; uniform float opacity; out vec4 outColor;
void main(){if(color.a==0.) discard;outColor=vec4(color.rgb,color.a*opacity);}`;

function topology(kind, detailed) {
  const comb = kind === "comb",
    sides = comb ? 12 : 6,
    faces = [],
    lines = [];
  const center = [0, 0, 1];
  const point = (i, r, z) => {
    const a = ((i + 0.5) * Math.PI * 2) / sides;
    return [
      Math.cos(a) * (comb ? 0.47 : 0.57) * r,
      Math.sin(a) * (comb ? 0.36 : 0.57) * r,
      z,
    ];
  };
  const vertex = (out, p, material, side, mask = 0) =>
    out.push(...p, material, side, mask);
  const face = (a, b, c, m, k) => {
    for (const p of [a, b, c]) vertex(faces, p, m, k);
  };
  const line = (a, b, m, mask = 0, side = 0) => {
    vertex(lines, a, m, side, mask);
    vertex(lines, b, m, side, mask);
  };
  const top = (i) => point(i, 0.99, 0),
    base = (i) => point(i, 0.99, -1),
    inner = (i) => point(i, 0.76, 1);
  const mix = (a, b, t) => a.map((v, i) => v + (b[i] - v) * t);
  for (let i = 0; i < sides; i++) {
    const j = (i + 1) % sides;
    if (kind === "outline") {
      // Broken strokes belong to other periods. Their interiors stay empty
      // and take no depth, so they never mask the selected work behind them.
      const a = top(i),
        b = top(j);
      if (i % 2) line(a, b, 8);
      else {
        line(a, mix(a, b, 0.42), 8);
        line(mix(a, b, 0.62), b, 8);
      }
      continue;
    }
    face(top(i), base(i), base(j), 0, i);
    face(top(i), base(j), top(j), 0, i);
    if (detailed) {
      face(top(i), inner(i), inner(j), 1, i);
      face(top(i), inner(j), top(j), 1, i);
      face(center, inner(i), inner(j), 2, i);
      line(inner(i), inner(j), 4);
    } else face(center, top(i), top(j), 2, i);
    line(top(i), top(j), 3, i === 0 ? 3 : 0, i);
  }
  if (kind === "outline") return { faces, lines };
  if (comb) {
    for (const [i, j] of [
      [1, 4],
      [0, 5],
      [11, 6],
      [10, 7],
    ])
      line(inner(i), inner(j), 7);
  } else if (detailed) {
    for (let k = 1; k <= 4; k++)
      line(
        mix(inner(0), inner(2), k / 5),
        mix(inner(5), inner(3), k / 5),
        5,
        1,
      );
    line(mix(inner(3), center, 0.28), mix(inner(0), center, 0.28), 6, 2);
    // A small open diamond marks planned work, including in monochrome.
    const points = [1, 0, 4, 3].map((i) => mix(inner(i), center, 0.5));
    points.forEach((p, i) => line(p, points[(i + 1) % 4], 6, 4));
  }
  return { faces, lines };
}

export function hiveSurface(gl, program) {
  const shader = program(vertexShader, fragmentShader);
  const u = Object.fromEntries(
    [
      "size",
      "origin",
      "rotation",
      "scale",
      "night",
      "bias",
      "opacity",
      "highlighted",
    ].map((k) => [k, gl.getUniformLocation(shader, k)]),
  );
  const vao = gl.createVertexArray(),
    mesh = gl.createBuffer(),
    instances = gl.createBuffer();
  gl.bindVertexArray(vao);
  gl.bindBuffer(gl.ARRAY_BUFFER, mesh);
  const vertices = [],
    templates = new Map();
  for (const kind of ["comb", "cell", "outline"]) {
    for (const detail of kind === "outline" ? [false] : [true, false]) {
      const { faces, lines } = topology(kind, detail);
      const first = vertices.length / 6;
      vertices.push(...faces, ...lines);
      templates.set(kind + detail, {
        first,
        faces: faces.length / 6,
        lines: lines.length / 6,
      });
    }
  }
  gl.bufferData(gl.ARRAY_BUFFER, new Float32Array(vertices), gl.STATIC_DRAW);
  gl.enableVertexAttribArray(0);
  gl.vertexAttribPointer(0, 3, gl.FLOAT, false, 24, 0);
  gl.enableVertexAttribArray(1);
  gl.vertexAttribPointer(1, 3, gl.FLOAT, false, 24, 12);
  gl.bindBuffer(gl.ARRAY_BUFFER, instances);
  for (const slot of [2, 3]) {
    gl.enableVertexAttribArray(slot);
    gl.vertexAttribDivisor(slot, 1);
  }
  gl.bindVertexArray(null);
  let tiles = [];
  function upload(layout) {
    const data = new Float32Array(layout.cells.length * 8);
    let offset = 0;
    tiles = layout.tiles.map((tile) => {
      const from = offset / 8;
      for (const c of tile.cells) {
        data[offset++] = c.x;
        data[offset++] = c.y;
        data[offset++] = c.radius;
        data[offset++] = c.rimZ;
        data[offset++] = c.status;
        data[offset++] = c.bucket;
        data[offset++] = c.groupIndex;
        data[offset++] = c.border;
      }
      return {
        kind: tile.outline ? "outline" : tile.kind,
        bounds: tile.bounds,
        from,
        count: tile.cells.length,
        radius: tile.cells[0].radius,
      };
    });
    gl.bindBuffer(gl.ARRAY_BUFFER, instances);
    gl.bufferData(gl.ARRAY_BUFFER, data, gl.STATIC_DRAW);
  }
  function draw(camera, angle, elevation, rect, state, opacity, highlighted) {
    const { width, height, night } = state;
    gl.useProgram(shader);
    gl.bindVertexArray(vao);
    gl.bindBuffer(gl.ARRAY_BUFFER, instances);
    gl.uniform2f(u.size, width, height);
    gl.uniform2f(u.origin, camera.centerX, camera.centerY);
    gl.uniform4f(
      u.rotation,
      Math.cos(angle),
      Math.sin(angle),
      Math.cos(elevation),
      Math.sin(elevation),
    );
    gl.uniform1f(u.scale, camera.scale);
    gl.uniform1f(u.night, night ? 1 : 0);
    gl.uniform1f(u.opacity, opacity);
    gl.uniform1f(u.highlighted, highlighted);
    const project = hiveProjection(camera, angle, elevation);
    const cx = rect.x + rect.w / 2,
      cy = rect.y + rect.h / 2;
    const spans = [];
    for (const tile of tiles) {
      const box = projectedBounds(tile.bounds, project);
      if (
        box.right < rect.x ||
        box.left > rect.x + rect.w ||
        box.bottom < rect.y ||
        box.top > rect.y + rect.h
      )
        continue;
      const dx = Math.max(box.left - cx, 0, cx - box.right) / rect.w;
      const dy = Math.max(box.top - cy, 0, cy - box.bottom) / rect.h;
      const detail =
        tile.kind === "comb" ||
        (tile.kind !== "outline" &&
          camera.scale * tile.radius >= (dx * dx + dy * dy < 0.12 ? 3.0 : 7.0));
      const template = templates.get(tile.kind + detail);
      const last = spans.at(-1);
      if (
        last &&
        last.template === template &&
        last.from + last.count === tile.from
      )
        last.count += tile.count;
      else spans.push({ template, from: tile.from, count: tile.count });
    }
    // Opaque faces for the whole visible hive precede ink, preserving depth
    // where detailed and simplified tiles overlap in a rotated view.
    for (const strokes of [false, true]) {
      gl.uniform1f(u.bias, strokes ? 0.0003 : 0);
      for (const { template, from, count } of spans) {
        if (!strokes && !template.faces) continue;
        gl.vertexAttribPointer(2, 4, gl.FLOAT, false, 32, from * 32);
        gl.vertexAttribPointer(3, 4, gl.FLOAT, false, 32, from * 32 + 16);
        gl.drawArraysInstanced(
          strokes ? gl.LINES : gl.TRIANGLES,
          strokes ? template.first + template.faces : template.first,
          strokes ? template.lines : template.faces,
          count,
        );
      }
    }
    gl.bindVertexArray(null);
  }
  return {
    upload,
    draw,
    dispose() {
      gl.deleteVertexArray(vao);
      gl.deleteBuffer(mesh);
      gl.deleteBuffer(instances);
      gl.deleteProgram(shader);
    },
  };
}
