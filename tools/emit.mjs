import { mkdirSync, writeFileSync, readFileSync, existsSync, rmSync } from "node:fs";
import { dirname, join } from "node:path";
import { walkFiles } from "./load.mjs";
import { extractAll, makeResolver } from "./extract.mjs";

const args = process.argv.slice(2);
const opt = (name, def) => {
  const i = args.indexOf(name);
  return i >= 0 ? args[i + 1] : def;
};
const chunkDir = opt("--chunks", "chunks");
const outDir = opt("--out", "proto");
const goModule = opt("--go-module", "github.com/you/balecli");
const namesFile = opt("--names", null);

const extra = [];
for (let i = 0; i < args.length; i++) if (args[i] === "--extra") extra.push(args[i + 1]);

const files = walkFiles(chunkDir).concat(extra);
const { info, codecs, services, enums } = extractAll(files);
const overrides = namesFile && existsSync(namesFile) ? JSON.parse(readFileSync(namesFile, "utf8")) : {};

const WRAPPERS = {
  bool: "BoolValue", string: "StringValue", int32: "Int32Value", int64: "Int64Value",
  uint32: "UInt32Value", uint64: "UInt64Value", float: "FloatValue", double: "DoubleValue", bytes: "BytesValue",
};

const wrapperKeys = new Map();
const entryKeys = new Set();
for (const fields of codecs.values()) {
  for (const f of fields) {
    if (f.map && f.target) entryKeys.add(f.target);
  }
}
for (const fields of codecs.values()) {
  for (const f of fields) {
    if (f.wrapper && f.target && !f.map) {
      const v = (codecs.get(f.target) || []).find((x) => x.name === "value");
      wrapperKeys.set(f.target, v && WRAPPERS[v.scalar] ? `google.protobuf.${WRAPPERS[v.scalar]}` : "google.protobuf.BytesValue");
    }
  }
}

const isMessage = (k) => codecs.has(k) && !wrapperKeys.has(k) && !entryKeys.has(k);

function entryOf(f) {
  const e = codecs.get(f.target) || [];
  return { key: e.find((x) => x.num === 1), value: e.find((x) => x.num === 2) };
}

function childKeys(key) {
  const out = [];
  for (const f of codecs.get(key)) {
    if (f.map) {
      const { value } = entryOf(f);
      if (value && value.target && isMessage(value.target)) out.push(value.target);
    } else if (f.target && isMessage(f.target)) out.push(f.target);
  }
  return out;
}

const pascal = (s) =>
  s.replace(/[^A-Za-z0-9]+(.)?/g, (_, c) => (c ? c.toUpperCase() : "")).replace(/^./, (c) => c.toUpperCase());
const snake = (s) =>
  s.replace(/([a-z0-9])([A-Z])/g, "$1_$2").replace(/([A-Z]+)([A-Z][a-z])/g, "$1_$2").toLowerCase();
const singular = (s) => (/ies$/.test(s) ? s.replace(/ies$/, "y") : /[^s]s$/.test(s) ? s.slice(0, -1) : s);

const pkgOfService = (name) => name.split(".").slice(0, -1).join(".");
const svcShort = (name) => name.split(".").slice(-1)[0];

const rootsByPkg = new Map();
const rootUses = new Map();
const serviceNamesByPkg = new Map();
for (const svc of services) {
  const pkg = pkgOfService(svc.name);
  if (!rootsByPkg.has(pkg)) rootsByPkg.set(pkg, []);
  if (!serviceNamesByPkg.has(pkg)) serviceNamesByPkg.set(pkg, new Set());
  serviceNamesByPkg.get(pkg).add(svcShort(svc.name));
  for (const m of svc.methods) {
    for (const [role, key] of [["Request", m.request], ["Response", m.response]]) {
      if (!isMessage(key)) continue;
      rootsByPkg.get(pkg).push(key);
      if (!rootUses.has(key)) rootUses.set(key, []);
      rootUses.get(key).push(`${m.name}${role}`);
    }
  }
}

const fixedNames = new Map();
const transportRoots = [];
for (const [key, fields] of codecs) {
  const names = new Set(fields.map((f) => f.name));
  if (names.has("handshakeRequest") && names.has("ping") && names.has("request")) {
    fixedNames.set(key, "ClientFrame");
    transportRoots.push(key);
  }
  if (names.has("handshakeResponse") && names.has("pong") && names.has("terminateSession")) {
    fixedNames.set(key, "ServerFrame");
    transportRoots.push(key);
  }
}
for (const [key, fields] of codecs) {
  const names = new Set(fields.map((f) => f.name));
  if (!(names.has("serviceName") && names.has("method") && names.has("payload") && names.has("metadata"))) continue;
  const meta = fields.find((f) => f.name === "metadata").target;
  fixedNames.set(meta, "Metadata");
  const item = (codecs.get(meta) || []).find((f) => f.name === "items");
  if (!item || !item.target) continue;
  fixedNames.set(item.target, "MetadataItem");
  const value = (codecs.get(item.target) || []).find((f) => f.name === "value");
  if (value && value.target) fixedNames.set(value.target, "MetadataValue");
}
if (transportRoots.length) rootsByPkg.set("bale.transport", transportRoots);

const reachedBy = new Map();
const depth = new Map();
for (const [pkg, roots] of rootsByPkg) {
  let frontier = [...new Set(roots)];
  const seen = new Set(frontier);
  let d = 0;
  while (frontier.length) {
    const next = [];
    for (const k of frontier) {
      if (!reachedBy.has(k)) reachedBy.set(k, new Set());
      reachedBy.get(k).add(pkg);
      if (!depth.has(k) || depth.get(k) > d) depth.set(k, d);
      for (const c of childKeys(k)) if (!seen.has(c)) {
        seen.add(c);
        next.push(c);
      }
    }
    frontier = next;
    d++;
  }
}

const COMMON = "bale.common";
const ORPHAN = "bale.unreferenced";
const ownerOf = new Map();
for (const k of codecs.keys()) {
  if (!isMessage(k)) continue;
  const r = reachedBy.get(k);
  ownerOf.set(k, !r ? ORPHAN : r.size === 1 ? [...r][0] : COMMON);
}

const parents = new Map();
for (const k of codecs.keys()) {
  if (!isMessage(k)) continue;
  for (const f of codecs.get(k)) {
    const targets = [];
    if (f.map) {
      const { value } = entryOf(f);
      if (value && value.target && isMessage(value.target)) targets.push(value.target);
    } else if (f.target && isMessage(f.target)) targets.push(f.target);
    for (const t of targets) {
      if (!parents.has(t)) parents.set(t, []);
      parents.get(t).push({ parent: k, field: f.name, repeated: f.repeated });
    }
  }
}

function structuralName(key) {
  const fields = codecs.get(key);
  if (!fields.length) return "Empty";
  return fields.slice(0, 3).map((f) => pascal(f.name)).join("");
}

const finalName = new Map();
const taken = new Map();
const claim = (scope, name) => {
  if (!taken.has(scope)) taken.set(scope, new Set(serviceNamesByPkg.get(scope) || []));
  const set = taken.get(scope);
  if (set.has(name)) return false;
  set.add(name);
  return true;
};

const order = [...ownerOf.keys()].sort((a, b) => {
  const da = depth.has(a) ? depth.get(a) : 1000;
  const db = depth.has(b) ? depth.get(b) : 1000;
  return da - db || (a < b ? -1 : 1);
});

for (const key of order) {
  const scope = ownerOf.get(key);
  let cands = [];
  if (overrides[key]) cands = [overrides[key]];
  else if (fixedNames.has(key)) cands = [fixedNames.get(key)];
  else if (rootUses.has(key)) {
    const uses = rootUses.get(key);
    cands = uses.length === 1 ? [uses[0]] : [structuralName(key), ...uses.slice(0, 1)];
  } else {
    const counts = new Map();
    for (const p of parents.get(key) || []) {
      const base = pascal(p.repeated ? singular(p.field) : p.field);
      counts.set(base, (counts.get(base) || 0) + 1);
    }
    cands = [...counts.entries()].sort((a, b) => b[1] - a[1] || a[0].length - b[0].length || (a[0] < b[0] ? -1 : 1)).map((e) => e[0]);
    if (!cands.length) cands = [structuralName(key)];
  }
  let name = null;
  for (const c of cands) if (claim(scope, c)) { name = c; break; }
  if (!name) {
    const base = cands[0];
    const par = (parents.get(key) || []).map((p) => finalName.get(p.parent)).find(Boolean);
    if (par && claim(scope, `${par}${base}`)) name = `${par}${base}`;
    else {
      let n = 2;
      while (!claim(scope, `${base}${n}`)) n++;
      name = `${base}${n}`;
    }
  }
  finalName.set(key, name);
}

const pkgDir = (pkg) => pkg.toLowerCase().split(".").join("/");
const goPkgName = (pkg) => pkg.toLowerCase().split(".").slice(-2).join("").replace(/[^a-z0-9]/g, "");
const fileOfPkg = (pkg) => {
  const segs = pkg.toLowerCase().split(".");
  const base = segs.length > 1 ? segs[segs.length - 2] : segs[0];
  return `${pkgDir(pkg)}/${/^v\d+$/.test(segs[segs.length - 1]) ? base : segs[segs.length - 1]}.proto`;
};

function typeRef(target, fromPkg, imports) {
  if (wrapperKeys.has(target)) {
    imports.add("google/protobuf/wrappers.proto");
    return wrapperKeys.get(target);
  }
  const owner = ownerOf.get(target);
  if (owner === fromPkg) return finalName.get(target);
  imports.add(fileOfPkg(owner));
  return `.${owner}.${finalName.get(target)}`;
}

function renderField(f, pkg, imports) {
  const name = snake(f.name);
  if (f.map) {
    const { key, value } = entryOf(f);
    const kt = key && key.scalar ? key.scalar : "string";
    let vt = "bytes";
    if (value) vt = value.target ? typeRef(value.target, pkg, imports) : value.scalar || "bytes";
    return `  map<${kt}, ${vt}> ${name} = ${f.num};`;
  }
  const t = f.target ? typeRef(f.target, pkg, imports) : f.scalar || "bytes";
  const prefix = f.repeated ? "repeated " : f.optional ? "optional " : "";
  return `  ${prefix}${t} ${name} = ${f.num};`;
}

const byPkg = new Map();
for (const [key, owner] of ownerOf) {
  if (!byPkg.has(owner)) byPkg.set(owner, []);
  byPkg.get(owner).push(key);
}
for (const pkg of rootsByPkg.keys()) if (!byPkg.has(pkg)) byPkg.set(pkg, []);
for (const svc of services) {
  const pkg = pkgOfService(svc.name);
  if (!byPkg.has(pkg)) byPkg.set(pkg, []);
}

if (existsSync(outDir)) rmSync(outDir, { recursive: true });
const written = [];
for (const [pkg, keys] of [...byPkg].sort((a, b) => (a[0] < b[0] ? -1 : 1))) {
  const imports = new Set();
  const bodies = [];
  const sortedKeys = keys.sort((a, b) => (finalName.get(a) < finalName.get(b) ? -1 : 1));
  for (const key of sortedKeys) {
    const fields = codecs.get(key);
    const used = new Set();
    const lines = [];
    for (const f of fields) {
      let n = snake(f.name);
      if (used.has(n)) f.name = `${f.name}${f.num}`;
      used.add(snake(f.name));
      lines.push(renderField(f, pkg, imports));
    }
    bodies.push(`// js ${key}\nmessage ${finalName.get(key)} {\n${lines.join("\n")}${lines.length ? "\n" : ""}}`);
  }
  for (const svc of services.filter((s) => pkgOfService(s.name) === pkg)) {
    const rpcs = svc.methods
      .slice()
      .sort((a, b) => (a.name < b.name ? -1 : 1))
      .map((m) => {
        const rq = typeRef(m.request, pkg, imports);
        const rs = typeRef(m.response, pkg, imports);
        return `  rpc ${m.name}(${m.requestStream ? "stream " : ""}${rq}) returns (${m.responseStream ? "stream " : ""}${rs});`;
      });
    bodies.push(`service ${svcShort(svc.name)} {\n${rpcs.join("\n")}\n}`);
  }
  const header = [
    'syntax = "proto3";',
    "",
    `package ${pkg};`,
    "",
    ...[...imports].sort().map((i) => `import "${i}";`),
    ...(imports.size ? [""] : []),
    `option go_package = "${goModule}/gen/${pkgDir(pkg)};${goPkgName(pkg)}";`,
    "",
  ].join("\n");
  const path = join(outDir, fileOfPkg(pkg));
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, `${header}\n${bodies.join("\n\n")}\n`);
  written.push(path);
}

const enumMap = new Map();
for (const e of enums) {
  const vals = e.values.filter(([n]) => n !== "UNRECOGNIZED");
  if (!vals.length) continue;
  if (!vals.every(([n, v]) => Number.isInteger(v) && /^[A-Z][A-Z0-9]*(_[A-Z0-9]+)+$/.test(n))) continue;
  const sig = JSON.stringify(vals);
  if (!enumMap.has(sig)) enumMap.set(sig, vals);
}
const enumDefs = [];
const usedEnumNames = new Set();
for (const vals of enumMap.values()) {
  const names = vals.map(([n]) => n);
  let base = names.length > 1 ? names[0].split("_")[0] : names[0];
  if (names.length > 1) {
    const parts = names.map((n) => n.split("_"));
    let i = 0;
    while (parts.every((p) => p.length > i + 1 && p[i] === parts[0][i])) i++;
    base = i > 0 ? parts[0].slice(0, i).join("_") : names[0].split("_")[0];
  }
  let name = pascal(base.toLowerCase());
  let n = 2;
  while (usedEnumNames.has(name)) name = `${pascal(base.toLowerCase())}${n++}`;
  usedEnumNames.add(name);
  const hasAlias = new Set(vals.map(([, v]) => v)).size !== vals.length;
  enumDefs.push(
    `message ${name} {\n  enum Value {\n${hasAlias ? "    option allow_alias = true;\n" : ""}${vals.map(([k, v]) => `    ${k} = ${v};`).join("\n")}\n  }\n}`,
  );
}
enumDefs.sort();
const enumPath = join(outDir, "bale/enums/enums.proto");
mkdirSync(dirname(enumPath), { recursive: true });
writeFileSync(enumPath, `syntax = "proto2";\n\npackage bale.enums;\n\noption go_package = "${goModule}/gen/bale/enums;enums";\n\n${enumDefs.join("\n\n")}\n`);
written.push(enumPath);

const names = {};
for (const [k, v] of [...finalName].sort((a, b) => (a[0] < b[0] ? -1 : 1))) names[k] = v;
writeFileSync(join(outDir, "names.json"), JSON.stringify(names, null, 2));

console.log(`${written.length} files, ${finalName.size} messages, ${services.length} services, ${enumDefs.length} enums`);
const per = [...byPkg].map(([p, k]) => `${p}:${k.length}`).sort();
console.log(per.join("  "));
