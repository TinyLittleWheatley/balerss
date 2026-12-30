import { readFileSync, readdirSync, statSync } from "node:fs";
import { join } from "node:path";
import * as acorn from "acorn";

export function walkFiles(dir, out = []) {
  for (const n of readdirSync(dir)) {
    const p = join(dir, n);
    if (statSync(p).isDirectory()) walkFiles(p, out);
    else if (p.endsWith(".js")) out.push(p);
  }
  return out;
}

function findEntryModules(ast) {
  let found = null;
  const visit = (node) => {
    if (found || !node || typeof node.type !== "string") return;
    if (node.type === "VariableDeclarator" && node.id.type === "Identifier" && node.id.name === "__webpack_modules__" && node.init && node.init.type === "ObjectExpression") {
      found = node.init;
      return;
    }
    for (const key of Object.keys(node)) {
      if (key === "type" || key === "start" || key === "end") continue;
      const v = node[key];
      if (Array.isArray(v)) v.forEach(visit);
      else if (v && typeof v.type === "string") visit(v);
    }
  };
  visit(ast);
  return found;
}

export function loadModules(files) {
  const modules = new Map();
  for (const file of files) {
    const src = readFileSync(file, "utf8");
    let ast;
    try {
      ast = acorn.parse(src, { ecmaVersion: "latest", sourceType: "script" });
    } catch (e) {
      console.error("parse fail", file, e.message);
      continue;
    }
    const entryMods = findEntryModules(ast);
    if (entryMods) {
      for (const prop of entryMods.properties) {
        if (prop.type !== "Property") continue;
        const id = String(prop.key.value ?? prop.key.name);
        modules.set(id, { id, file, src, node: prop.value });
      }
    }
    for (const stmt of ast.body) {
      const call = stmt.type === "ExpressionStatement" ? stmt.expression : null;
      if (!call || call.type !== "CallExpression") continue;
      const callee = call.callee;
      if (!(callee.type === "MemberExpression" && callee.property.name === "push")) continue;
      const arg = call.arguments[0];
      if (!arg || arg.type !== "ArrayExpression" || arg.elements.length < 2) continue;
      const obj = arg.elements[1];
      if (!obj || obj.type !== "ObjectExpression") continue;
      for (const prop of obj.properties) {
        const id = String(prop.key.value ?? prop.key.name);
        modules.set(id, { id, file, src, node: prop.value });
      }
    }
  }
  return modules;
}
