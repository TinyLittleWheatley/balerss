import { writeFileSync } from "node:fs";
import { walkFiles, loadModules } from "./load.mjs";

const SCALARS = new Set([
  "double", "float", "int32", "int64", "uint32", "uint64", "sint32", "sint64",
  "fixed32", "fixed64", "sfixed32", "sfixed64", "bool", "string", "bytes",
]);

function walk(node, fn, parent = null) {
  if (!node || typeof node.type !== "string") return;
  if (fn(node, parent) === false) return;
  for (const key of Object.keys(node)) {
    if (key === "type" || key === "start" || key === "end") continue;
    const v = node[key];
    if (Array.isArray(v)) for (const c of v) walk(c, fn, node);
    else if (v && typeof v.type === "string") walk(v, fn, node);
  }
}

const propName = (p) => (p.key.type === "Identifier" ? p.key.name : String(p.key.value));
const isMethod = (obj, name) => obj.properties.some((p) => p.type === "Property" && propName(p) === name);
const getProp = (obj, name) => obj.properties.find((p) => p.type === "Property" && propName(p) === name);

function litValue(node) {
  if (!node) return undefined;
  if (node.type === "Literal") return node.value;
  if (node.type === "UnaryExpression" && node.operator === "!" && node.argument.type === "Literal") return !node.argument.value;
  return undefined;
}

export function analyze(modules) {
  const info = new Map();
  for (const m of modules.values()) {
    const fn = m.node;
    if (!fn.params) continue;
    const [modP, expP, reqP] = fn.params.map((p) => (p.type === "Identifier" ? p.name : null));
    const rec = {
      id: m.id, src: m.src, imports: new Map(), getters: new Map(), inline: new Map(),
      codecs: new Map(), fnDecls: new Map(), services: [], methods: [], enums: [],
    };
    info.set(m.id, rec);
    walk(fn.body, (node, parent) => {
      if (node.type === "FunctionDeclaration" && node.id) rec.fnDecls.set(node.id.name, node);
      if (node.type === "VariableDeclarator" && node.id.type === "Identifier" && node.init) {
        const init = node.init;
        if (reqP && init.type === "CallExpression" && init.callee.type === "Identifier" && init.callee.name === reqP && init.arguments.length === 1 && init.arguments[0].type === "Literal") {
          rec.imports.set(node.id.name, String(init.arguments[0].value));
        }
        if (init.type === "ObjectExpression") {
          if (isMethod(init, "encode") && isMethod(init, "decode")) rec.codecs.set(node.id.name, init);
          if (isMethod(init, "serviceName") && init.properties.length === 1) {
            rec.services.push({ varName: node.id.name, name: litValue(getProp(init, "serviceName").value) });
          }
          if (isMethod(init, "methodName") && isMethod(init, "requestType") && isMethod(init, "responseType")) {
            rec.methods.push(init);
          }
        }
      }
      if (node.type === "CallExpression" && expP && reqP && node.callee.type === "MemberExpression" && node.callee.object.type === "Identifier" && node.callee.object.name === reqP && node.callee.property.name === "d" && node.arguments.length >= 2 && node.arguments[0].type === "Identifier" && node.arguments[0].name === expP) {
        const getters = node.arguments[1];
        if (getters.type === "ObjectExpression") {
          for (const p of getters.properties) {
            if (p.type !== "Property") continue;
            const v = p.value;
            let expr = null;
            if (v.type === "ArrowFunctionExpression" && v.expression) expr = v.body;
            else if (v.body && v.body.type === "BlockStatement" && v.body.body[0] && v.body.body[0].type === "ReturnStatement") expr = v.body.body[0].argument;
            if (expr) rec.getters.set(propName(p), expr);
          }
        }
        const inline = node.arguments[2];
        if (inline && inline.type === "ObjectExpression") {
          for (const p of inline.properties) {
            if (p.type !== "Property") continue;
            if (p.value.type === "ObjectExpression" && isMethod(p.value, "encode") && isMethod(p.value, "decode")) {
              rec.inline.set(propName(p), p.value);
            } else if (p.value.type === "Identifier") {
              rec.getters.set(propName(p), p.value);
            }
          }
        }
      }
      if (node.type === "SequenceExpression") {
        const values = [];
        for (const ex of node.expressions) {
          if (ex.type === "AssignmentExpression" && ex.left.type === "MemberExpression" && ex.left.computed && ex.left.property.type === "AssignmentExpression") {
            const inner = ex.left.property;
            if (inner.left.type === "MemberExpression" && !inner.left.computed && inner.right.type === "Literal" && typeof inner.right.value === "number" && ex.right.type === "Literal" && ex.right.value === inner.left.property.name) {
              values.push([inner.left.property.name, inner.right.value]);
            }
          }
        }
        if (values.length >= 1) rec.enums.push({ values });
      }
    });
  }
  return info;
}

export function makeResolver(info) {
  const seen = new Set();
  function resolveExpr(modId, expr, depth = 0) {
    const rec = info.get(modId);
    if (!rec || !expr || depth > 12) return null;
    if (expr.type === "Identifier") {
      if (rec.codecs.has(expr.name)) return `${modId}:${expr.name}`;
      return null;
    }
    if (expr.type === "MemberExpression" && !expr.computed && expr.object.type === "Identifier") {
      const target = rec.imports.get(expr.object.name);
      if (!target) return null;
      return resolveExport(target, expr.property.name, depth + 1);
    }
    return null;
  }
  function resolveExport(modId, name, depth = 0) {
    const rec = info.get(modId);
    if (!rec) return null;
    if (rec.inline.has(name)) return `${modId}:@${name}`;
    const g = rec.getters.get(name);
    if (!g) return null;
    return resolveExpr(modId, g, depth + 1);
  }
  function codecNode(key) {
    const [modId, local] = [key.slice(0, key.indexOf(":")), key.slice(key.indexOf(":") + 1)];
    const rec = info.get(modId);
    return local.startsWith("@") ? rec.inline.get(local.slice(1)) : rec.codecs.get(local);
  }
  return { resolveExpr, resolveExport, codecNode };
}

function defaultsOf(rec, decodeFn, msgVar) {
  const out = new Map();
  let obj = null;
  walk(decodeFn.body, (n) => {
    if (obj) return false;
    if (n.type === "VariableDeclarator" && n.id.type === "Identifier" && n.id.name === msgVar && n.init) {
      if (n.init.type === "ObjectExpression") obj = n.init;
      else if (n.init.type === "CallExpression" && n.init.callee.type === "Identifier" && rec.fnDecls.has(n.init.callee.name)) {
        const f = rec.fnDecls.get(n.init.callee.name);
        walk(f.body, (r) => {
          if (!obj && r.type === "ReturnStatement" && r.argument && r.argument.type === "ObjectExpression") obj = r.argument;
        });
      }
    }
  });
  if (obj) for (const p of obj.properties) if (p.type === "Property") out.set(propName(p), p.value);
  return out;
}

export function parseCodec(modId, rec, codecObj, resolver) {
  const dec = getProp(codecObj, "decode").value;
  let msgVar = null;
  let readerVar = null;
  for (const st of dec.body.body) {
    if (st.type === "ReturnStatement" && st.argument && st.argument.type === "Identifier") msgVar = st.argument.name;
  }
  const first = dec.body.body[0];
  if (first && first.type === "VariableDeclaration") {
    const d = first.declarations[0];
    readerVar = d.id.name;
  }
  const defaults = defaultsOf(rec, dec, msgVar);
  const fields = new Map();
  walk(dec.body, (sw) => {
    if (sw.type !== "SwitchStatement") return;
    for (const c of sw.cases) {
      if (!c.test || c.test.type !== "Literal") continue;
      const num = c.test.value;
      let name = null;
      let scalar = null;
      let refExpr = null;
      let wrapper = false;
      let pushed = false;
      const lengthArgs = new Set();
      for (const st of c.consequent) {
        walk(st, (n) => {
          if (n.type === "CallExpression" && n.callee.type === "MemberExpression" && !n.callee.computed && n.callee.property.name === "decode") {
            for (const a of n.arguments) lengthArgs.add(a);
          }
        });
      }
      for (const st of c.consequent) {
        walk(st, (n, parent) => {
          if (n.type === "CallExpression" && n.callee.type === "MemberExpression" && !n.callee.computed) {
            const pn = n.callee.property.name;
            if (pn === "decode" && n.arguments[0] && n.arguments[0].type === "Identifier" && n.arguments[0].name === readerVar) {
              if (!refExpr) refExpr = n.callee.object;
              if (parent && parent.type === "MemberExpression" && parent.object === n && !parent.computed && parent.property.name === "value") wrapper = true;
            }
            if (pn === "push" && n.callee.object.type === "MemberExpression" && n.callee.object.object.type === "Identifier" && n.callee.object.object.name === msgVar) pushed = true;
            if (SCALARS.has(pn) && !lengthArgs.has(n) && n.arguments.length === 0 && n.callee.object.type === "Identifier" && n.callee.object.name === readerVar) {
              if (!scalar) scalar = pn;
            }
          }
          if (!name && n.type === "MemberExpression" && !n.computed && n.object.type === "Identifier" && n.object.name === msgVar) name = n.property.name;
        });
      }
      const prev = fields.get(num);
      const cur = { num, name, scalar, refExpr, wrapper, pushed };
      if (!prev) fields.set(num, cur);
      else {
        if (!prev.name) prev.name = name;
        if (!prev.scalar) prev.scalar = scalar;
        if (!prev.refExpr) prev.refExpr = refExpr;
        prev.wrapper ||= wrapper;
        prev.pushed ||= pushed;
      }
    }
    return false;
  });
  const out = [];
  for (const f of [...fields.values()].sort((a, b) => a.num - b.num)) {
    const def = defaults.get(f.name);
    const isArray = (def && def.type === "ArrayExpression") || f.pushed;
    const isMapDef = def && def.type === "ObjectExpression" && def.properties.length === 0;
    const isUndef = def && def.type === "UnaryExpression" && def.operator === "void";
    const target = f.refExpr ? resolver.resolveExpr(modId, f.refExpr) : null;
    out.push({
      num: f.num, name: f.name || `field${f.num}`, scalar: f.scalar, target,
      unresolved: !!f.refExpr && !target, wrapper: f.wrapper,
      repeated: !!isArray && !isMapDef, map: !!isMapDef, optional: !!isUndef && !!f.scalar && !f.refExpr,
    });
  }
  return out;
}

export function extractAll(files) {
  const modules = loadModules(files);
  const info = analyze(modules);
  const resolver = makeResolver(info);
  const codecs = new Map();
  for (const [modId, rec] of info) {
    for (const [local, obj] of rec.codecs) codecs.set(`${modId}:${local}`, { modId, obj });
    for (const [name, obj] of rec.inline) codecs.set(`${modId}:@${name}`, { modId, obj });
  }
  const parsed = new Map();
  for (const [key, { modId, obj }] of codecs) parsed.set(key, parseCodec(modId, info.get(modId), obj, resolver));
  const services = new Map();
  for (const [modId, rec] of info) {
    for (const svc of rec.services) services.set(`${modId}:${svc.varName}`, { name: svc.name, modId, methods: [] });
    for (const mo of rec.methods) {
      const svcExpr = getProp(mo, "service").value;
      const svc = svcExpr.type === "Identifier" ? services.get(`${modId}:${svcExpr.name}`) : null;
      if (!svc) continue;
      let req = null;
      let res = null;
      walk(getProp(mo, "requestType").value, (n) => {
        if (!req && n.type === "CallExpression" && n.callee.type === "MemberExpression" && n.callee.property.name === "encode" && n.arguments[0] && n.arguments[0].type === "ThisExpression") req = resolver.resolveExpr(modId, n.callee.object);
      });
      walk(getProp(mo, "responseType").value, (n) => {
        if (!res && n.type === "CallExpression" && n.callee.type === "MemberExpression" && n.callee.property.name === "decode") res = resolver.resolveExpr(modId, n.callee.object);
      });
      svc.methods.push({
        name: litValue(getProp(mo, "methodName").value),
        requestStream: litValue(getProp(mo, "requestStream").value) === true,
        responseStream: litValue(getProp(mo, "responseStream").value) === true,
        request: req, response: res,
      });
    }
  }
  const enums = [];
  for (const [modId, rec] of info) for (const e of rec.enums) enums.push({ modId, values: e.values });
  return { info, codecs: parsed, services: [...services.values()], enums };
}
