// notices.mjs collects the licenses of every npm package whose code is in the app's web
// export, for scripts/mknotices to render into the release's notices (#519). Which packages
// are in the export is read from its source maps, so a package the build only uses (the CLI,
// the bundler, the tests' tools) is not named, and one the bundle carries is never missed.
//
// Usage: node scripts/notices.mjs <directory holding the export's .map files> <output.json>
// It reads only this app's node_modules, writes one JSON document, and fails on anything it
// cannot read rather than writing a shorter list.
import { readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { join, relative, resolve, sep } from "node:path";

const [mapsDir, out] = process.argv.slice(2);
if (!mapsDir || !out) {
  console.error("usage: node scripts/notices.mjs <maps directory> <output.json>");
  process.exit(2);
}

const root = process.cwd();

function maps(dir) {
  const found = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const p = join(dir, entry.name);
    if (entry.isDirectory()) {
      found.push(...maps(p));
    } else if (entry.isFile() && entry.name.endsWith(".map")) {
      found.push(p);
    }
  }

  return found;
}

// packageDir is the directory of the package a bundled source belongs to, as a path under
// the app: its last node_modules segment and the package's name after it (two segments for
// a scoped package), or null for the app's own code. Metro names a source by its path from the
// app's root with a leading slash ("/node_modules/react/index.js"), never the host's absolute
// path, which is part of why the export is the same from any checkout.
function packageDir(source) {
  const parts = resolve(root, source.replace(/^\/+/, "")).split(sep);
  const at = parts.lastIndexOf("node_modules");
  if (at < 0) {
    return null;
  }
  const end = at + (parts[at + 1]?.startsWith("@") ? 3 : 2);
  if (end >= parts.length) {
    throw new Error(`a bundled source names no package: ${source}`);
  }
  const rel = relative(root, parts.slice(0, end).join(sep));
  if (rel.startsWith("..") || !rel.startsWith("node_modules")) {
    throw new Error(`a bundled source is outside the app's node_modules: ${source}`);
  }

  return rel;
}

const licenseName = /^(licen[cs]e|copying|notice)(\.|-|$)/i;

const dirs = new Set();
const mapFiles = maps(mapsDir);
if (mapFiles.length === 0) {
  throw new Error(`no source map under ${mapsDir}`);
}
// sourcesOf is every source a map names: its own, or, for an index map (one of sections, as
// Metro writes a chunk shared by several bundles), each section's.
function sourcesOf(map, file) {
  if (Array.isArray(map.sources)) {
    return map.sources;
  }
  if (Array.isArray(map.sections)) {
    return map.sections.flatMap((s) => sourcesOf(s.map ?? {}, file));
  }
  throw new Error(`${file} holds no sources and no sections`);
}

for (const file of mapFiles) {
  const map = JSON.parse(readFileSync(file, "utf8"));
  for (const source of sourcesOf(map, file)) {
    const dir = packageDir(source);
    if (dir !== null) {
      dirs.add(dir);
    }
  }
}

const packages = [];
for (const dir of dirs) {
  const meta = JSON.parse(readFileSync(join(root, dir, "package.json"), "utf8"));
  if (typeof meta.name !== "string" || typeof meta.version !== "string") {
    throw new Error(`${dir}/package.json names no name or version`);
  }
  const license = typeof meta.license === "string" ? meta.license : "";
  const files = readdirSync(join(root, dir))
    .filter((name) => licenseName.test(name) && statSync(join(root, dir, name)).isFile())
    .sort()
    .map((name) => ({ name, text: readFileSync(join(root, dir, name), "utf8") }));
  if (license === "" && files.length === 0) {
    throw new Error(`${meta.name}@${meta.version} states no license and ships no license file`);
  }
  packages.push({ name: meta.name, license, files });
}

// ONE ENTRY A PACKAGE, its licenses and their files each once, in one order, so the file is the
// same from any build. VERSIONS ARE LEFT OUT, as scripts/mknotices leaves out a module's: a
// license travels with the package, and a bump that changes none changes nothing here.
const byName = new Map();
for (const p of packages) {
  const entry = byName.get(p.name) ?? { name: p.name, licenses: new Set(), files: new Map() };
  if (p.license !== "") {
    entry.licenses.add(p.license);
  }
  for (const f of p.files) {
    entry.files.set(`${f.name}\0${f.text}`, f);
  }
  byName.set(p.name, entry);
}
const byKey = (a, b) => (a < b ? -1 : a > b ? 1 : 0);
const sorted = [...byName.values()]
  .sort((a, b) => byKey(a.name, b.name))
  .map((e) => ({
    name: e.name,
    license: [...e.licenses].sort(byKey).join(" AND "),
    files: [...e.files.entries()].sort((a, b) => byKey(a[0], b[0])).map(([, f]) => f),
  }));

writeFileSync(out, JSON.stringify({ packages: sorted }, null, 2) + "\n");
console.log(`notices: ${sorted.length} packages`);
