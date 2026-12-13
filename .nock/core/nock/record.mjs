// What each test file depends on, for vitest (`dependencies.py`): a setup file that, when NOCK_RECORD names a
// directory, writes there, for the test file it runs before, every file of the repository (NOCK_RECORD_ROOT) it
// read through node:fs, every directory it listed (`dir/`), and every module vitest evaluated for it (each test
// file gets modules of its own, as vitest isolates them). Without vitest's module graph to read, the test file
// depends on everything.
import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterAll, expect } from "vitest";

const directory = process.env.NOCK_RECORD;
const root = process.env.NOCK_RECORD_ROOT;
const FORMAT = 1;
const OUTSIDE = new Set(["node_modules", ".git", ".venv"]);
const STATE = Symbol.for("nock.record");
const READS = [
  "readFileSync", "readFile", "existsSync", "exists", "statSync", "stat", "lstatSync", "lstat", "accessSync",
  "access", "openSync", "open", "createReadStream",
];
const LISTS = ["readdirSync", "readdir", "opendirSync", "opendir"];
const PROMISED_READS = ["readFile", "stat", "lstat", "access", "open"];
const PROMISED_LISTS = ["readdir", "opendir"];
const GLOBS = ["globSync", "glob"];

/** `target` relative to the root (`dir/` for a directory), or undefined outside it or in what it installs. */
function relative(target, folder) {
  let text = target;
  if (target instanceof URL) text = fileURLToPath(target);
  else if (Buffer.isBuffer(target)) text = target.toString();
  if (typeof text !== "string") return undefined;
  const found = path.relative(root, path.resolve(text));
  if (found.startsWith("..") || path.isAbsolute(found)) return undefined;
  const parts = found ? found.split(path.sep) : [];
  if (parts.some((part) => OUTSIDE.has(part))) return undefined;
  const key = parts.join("/");
  return folder ? `${key}/` : key;
}

/** The directory a glob searches: its literal parts before the first wildcard. */
function searched(pattern, options) {
  const parts = [];
  for (const part of String(pattern).split("/")) {
    if (/[*?[{]/.test(part)) break;
    parts.push(part);
  }
  const base = typeof options?.cwd === "string" ? options.cwd : options?.cwd ? fileURLToPath(options.cwd) : "";
  return path.join(base, parts.join("/") || ".");
}

function wrap(owner, name, state, key) {
  const original = owner[name];
  if (typeof original !== "function") return;
  const wrapped = function (target, ...rest) {
    try {
      const found = key(target, rest[0]);
      if (found !== undefined) state.reads.add(found);
    } catch {}
    return original.call(this, target, ...rest);
  };
  for (const symbol of Object.getOwnPropertySymbols(original)) wrapped[symbol] = original[symbol];
  owner[name] = wrapped;
}

function install() {
  const state = { reads: new Set() };
  const read = (target) => relative(target, false);
  const list = (target) => relative(target, true);
  const glob = (patterns, options) =>
    (Array.isArray(patterns) ? patterns : [patterns]).map((pattern) => relative(searched(pattern, options), true))[0];
  for (const name of READS) wrap(fs, name, state, read);
  for (const name of LISTS) wrap(fs, name, state, list);
  for (const name of GLOBS) wrap(fs, name, state, glob);
  for (const name of PROMISED_READS) wrap(fs.promises, name, state, read);
  for (const name of PROMISED_LISTS) wrap(fs.promises, name, state, list);
  for (const name of GLOBS) wrap(fs.promises, name, state, glob);
  syncBuiltinESMExports();
  return state;
}

if (directory && root) {
  globalThis[STATE] ??= install();
  const state = globalThis[STATE];
  state.reads = new Set();
  const test = relative(expect.getState().testPath, false);
  afterAll(() => {
    if (!test) return;
    const modules = globalThis.__vitest_worker__?.evaluatedModules?.fileToModulesMap;
    if (modules instanceof Map) {
      for (const file of modules.keys()) {
        const bare = String(file).split("?")[0];
        const found = path.isAbsolute(bare) ? relative(bare, false) : undefined;
        if (found !== undefined) state.reads.add(found);
      }
    } else {
      state.reads.add("/");
    }
    const fragment = { format: FORMAT, tests: { [test]: [...state.reads].sort() }, session: [], edges: {} };
    const name = `${process.pid}-${Math.random().toString(16).slice(2)}.json`;
    fs.mkdirSync(directory, { recursive: true });
    fs.writeFileSync(path.join(directory, `${name}.partial`), JSON.stringify(fragment));
    fs.renameSync(path.join(directory, `${name}.partial`), path.join(directory, name));
  });
}
