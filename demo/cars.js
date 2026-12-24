// Draws the cabs as small 3D models in one MapLibre custom layer (three.js).
// Model space is in metres: x is forward, y left, z up.
function carGeometry(parts) {
  const pos = [], col = [];
  for (const [geo, color, alpha = 1] of parts) {
    const g = geo.index ? geo.toNonIndexed() : geo, c = new THREE.Color(color);
    pos.push(...g.attributes.position.array);
    for (let i = 0; i < g.attributes.position.count; i++) {
      col.push(c.r, c.g, c.b, Array.isArray(alpha) ? alpha[i] : alpha);
    }
  }
  const out = new THREE.BufferGeometry();
  out.setAttribute('position', new THREE.Float32BufferAttribute(pos, 3));
  out.setAttribute('color', new THREE.Float32BufferAttribute(col, 4));
  out.computeVertexNormals();
  return out;
}

const box = (l, w, h, x, y, z) => new THREE.BoxGeometry(l, w, h).translate(x, y, z);

// A slab with rounded corners, from z up.
function slab(l, w, h, r, x, z, bevel = 0.12) {
  const s = new THREE.Shape(), a = l / 2 - bevel, b = w / 2 - bevel;
  s.moveTo(-a + r, -b).lineTo(a - r, -b).quadraticCurveTo(a, -b, a, -b + r).lineTo(a, b - r).quadraticCurveTo(a, b, a - r, b)
    .lineTo(-a + r, b).quadraticCurveTo(-a, b, -a, b - r).lineTo(-a, -b + r).quadraticCurveTo(-a, -b, -a + r, -b);
  return new THREE.ExtrudeGeometry(s, { depth: h - 2 * bevel, bevelSize: bevel, bevelThickness: bevel, bevelSegments: 2, curveSegments: 4 })
    .translate(x, 0, z + bevel);
}

// The glasshouse: a box whose top is shorter and narrower than its base.
function cabin() {
  const g = new THREE.BoxGeometry(2.7, 1.72, 0.62), p = g.attributes.position;
  for (let i = 0; i < p.count; i++) if (p.getZ(i) > 0) p.setXY(i, p.getX(i) * 0.66 - 0.08, p.getY(i) * 0.84);
  return g.translate(-0.3, 0, 1.32);
}

// Free cabs are yellow, cabs with a rider dark grey, off-duty cabs faded.
function cabModel(paint, light) {
  const dark = '#12151c', parts = [
    [slab(4.8, 2, 0.75, 0.45, 0, 0.32), paint],
    [cabin(), '#33404f'],
    [slab(2, 1.56, 0.16, 0.25, -0.38, 1.58, 0.05), paint],
    [box(0.34, 0.95, 0.26, -0.3, 0, 1.86), light],
    [box(0.08, 1.5, 0.16, -2.4, 0, 0.78), '#ff3b2f'],
  ];
  for (const y of [-1, 1]) {
    parts.push([box(0.1, 0.42, 0.18, 2.38, y * 0.66, 0.74), '#ffffff']);
    for (const x of [-1.45, 1.45]) {
      parts.push([new THREE.CylinderGeometry(0.4, 0.4, 0.26, 12).translate(x, y * 0.92, 0.4), dark]);
    }
    for (let i = 0; i < 6; i++) parts.push([box(0.26, 0.03, 0.18, -1.05 + i * 0.42, y * 1.01, 0.72), dark]); // checker stripe
  }
  return carGeometry(parts);
}

// Soft shadow under the car.
function groundModel() {
  const tri = (pts) => new THREE.BufferGeometry().setAttribute('position', new THREE.Float32BufferAttribute(pts.flat(), 3));
  const parts = [], ring = [];
  for (let i = 0; i <= 20; i++) ring.push([Math.cos(i * Math.PI / 10) * 3.3, Math.sin(i * Math.PI / 10) * 1.75, 0.02]);
  for (let i = 0; i < 20; i++) parts.push([tri([[0, 0, 0.02], ring[i], ring[i + 1]]), '#17191f', [0.6, 0, 0]]);
  return carGeometry(parts);
}

// Drawn length of a cab in metres: LEN, or less when zoomed in close. Never
// more, because LEN is the room the cabs keep free for each other.
function cabLength(map) {
  const perPixel = 40075016 * Math.cos(map.getCenter().lat * Math.PI / 180) / (512 * 2 ** map.getZoom());
  return Math.min(LEN, perPixel * 48);
}

// getCabs returns [{ lon, lat, angle, tone: 'free' | 'busy' | 'off' | 'mine' }].
function carLayer(max, getCabs) {
  let renderer, scene, camera, bodies, ground, origin, unit;
  return {
    id: 'cars', type: 'custom', renderingMode: '3d',
    onAdd(map, gl) {
      this.map = map;
      origin = maplibregl.MercatorCoordinate.fromLngLat(map.getCenter());
      unit = origin.meterInMercatorCoordinateUnits();
      renderer = new THREE.WebGLRenderer({ canvas: map.getCanvas(), context: gl, antialias: true });
      renderer.autoClear = false;
      scene = new THREE.Scene();
      camera = new THREE.Camera();
      scene.add(new THREE.AmbientLight(0xffffff, 0.72));
      const sun = new THREE.DirectionalLight(0xffffff, 0.6);
      sun.position.set(-0.5, -0.7, 1.4);
      scene.add(sun);
      const paint = new THREE.MeshLambertMaterial({ vertexColors: true, side: THREE.DoubleSide });
      const cab = (color, light) => new THREE.InstancedMesh(cabModel(color, light), paint, max);
      bodies = { free: cab('#ffc21a', '#fff6d8'), busy: cab('#6f7785', '#3f4551'), off: cab('#d9c78f', '#b9ab80') };
      bodies.mine = bodies.free;
      ground = new THREE.InstancedMesh(groundModel(), new THREE.MeshBasicMaterial({ vertexColors: true, transparent: true, depthWrite: false, side: THREE.DoubleSide }), max);
      for (const m of [ground, bodies.free, bodies.busy, bodies.off]) { m.frustumCulled = false; scene.add(m); }
    },
    render(gl, matrix) {
      const size = cabLength(this.map) / 4.8, m = new THREE.Matrix4(), up = new THREE.Vector3(0, 0, 1), q = new THREE.Quaternion();
      let n = 0;
      for (const b of Object.values(bodies)) b.count = 0;
      for (const c of getCabs()) {
        const at = maplibregl.MercatorCoordinate.fromLngLat([c.lon, c.lat]);
        m.compose(new THREE.Vector3((at.x - origin.x) / unit, (origin.y - at.y) / unit, 0), q.setFromAxisAngle(up, c.angle), new THREE.Vector3(size, size, size));
        const body = bodies[c.tone];
        body.setMatrixAt(body.count++, m);
        ground.setMatrixAt(n, m);
        n++;
      }
      ground.count = n;
      for (const mesh of [ground, bodies.free, bodies.busy, bodies.off]) mesh.instanceMatrix.needsUpdate = true;
      camera.projectionMatrix = new THREE.Matrix4().fromArray(matrix)
        .multiply(new THREE.Matrix4().makeTranslation(origin.x, origin.y, 0).scale(new THREE.Vector3(unit, -unit, unit)));
      renderer.resetState();
      renderer.clearDepth(); // cabs are larger than life, so never let a building cut them
      renderer.render(scene, camera);
    },
  };
}
