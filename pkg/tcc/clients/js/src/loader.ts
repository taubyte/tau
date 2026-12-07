// Loads and instantiates the tcc wasm module and exposes its compile/decompile
// entry points. The Go program registers `globalThis.tcc` synchronously during
// startup (before it blocks), so the exported functions are available as soon as
// go.run() returns control.

import { makeSyncFs, flush, type SyncFs, type AsyncFs } from "./fs.js";

export interface CompileOptions {
  /** Git branch the compile is pinned to (default: the compiler's default). */
  branch?: string;
  /** Cloud FQDN to pin the compile to (optional). */
  cloud?: string;
  /** The deployment compiled for, when the project declares environments. */
  environment?: string;
  /**
   * The project's id, which the cloud issued when the project was created. The
   * repository never holds it. Omitted: a draft no cloud has created yet, compiled under
   * the nil UUID.
   */
  project?: string;
}

/**
 * Which regions the views are cut for. Omitted: the build with no regions, one view
 * `default` (what a deploy with no regions publishes), refusing a region the project names.
 * `"named"`: a preview of every
 * region the project names. A list: a preview of exactly those.
 */
export interface ViewsOptions extends CompileOptions {
  regions?: "named" | string[];
}

/** How a resource is held in one region. */
export type Role =
  | "anywhere" | "single" | "active" | "primary" | "standby"
  | "placed" | "needed" | "follows" | "scope";

/** Something the cut had to say: a placement concern, or an edge it refused. */
export interface ViewNote {
  severity: "broken" | "check" | "note" | string;
  kind: string;
  name: string;
  scope?: string;
  id?: string;
  title: string;
  detail?: string;
}

/** One region's view: the compiled object as that region holds it, ids unchanged. */
export interface RegionView {
  object: Record<string, unknown>;
  /** Compiled id -> how it is held there. */
  roles: Record<string, Role>;
  /** A region served with nothing placed in it — unlike one not served at all. */
  empty: boolean;
}

export interface ViewsResult {
  /** Every region the views were cut for, one view each. */
  destinations: string[];
  /** Every region the project names, for offering a preview. */
  named: string[];
  /** Absent when the cut was refused; `refused` then says why and `notes` say what.
   *  (Not `error`: that key is a failed call, and a refused cut is an answer.) */
  views?: Record<string, RegionView>;
  notes: ViewNote[];
  refused?: string;
  /** The whole compiled object (sessions only). */
  canonical?: Record<string, unknown>;
}

export interface Validation {
  key: string;
  value: unknown;
  validator: string;
  context: Record<string, unknown>;
}

export interface CompileResult {
  object: Record<string, unknown>;
  indexes: Record<string, unknown>;
  validations: Validation[];
  /** One view per region, cut from what runs (stateless compile only). */
  views?: ViewsResult;
}

/** One audit finding over what runs. A `broken` one refuses the publish. */
export interface Finding {
  severity: "broken" | "check" | "note";
  kind: string;
  name: string;
  /** Namespace path, "" at the project root. */
  scope: string;
  title: string;
  detail: string;
  /** The compiled resource it is about, "" when there is none to point at. */
  id: string;
}

/** A resource or a scope, as compiled. */
export interface Instance {
  id: string;
  kind: string;
  name: string;
  scope: string;
  fields: Record<string, unknown>;
}

/** One relationship, already resolved and pointing the way the action goes. */
export interface Relation {
  from: string;
  to: string;
  /** The target's kind. */
  kind: string;
  verb: string;
  class: "use" | "handoff" | "policy" | "reference";
  /** The resource it is written in, and the authored field writing it. A resource's
   *  referrers are `relations.filter(r => r.by.resource !== id && (r.to === id || r.from === id))`. */
  by: Declarer;
}

/** Where a relation is written: a delivered verb runs toward its declarer, so this is
 *  `to` for those and `from` for the rest. */
export interface Declarer {
  resource: string;
  field: string[];
}

/** Where a resource is reached. */
export interface ResourceName {
  name: string;
  zone: string;
  fqdn: string;
  generated: boolean;
}

/** A resource a lowering made, and the authored one it came from. */
export interface Produced {
  from: string;
  at: string;
  kind: string;
  name: string;
  scope: string;
}

/** A value a lowering wrote into a resource somebody did write. */
export interface Granted {
  on: string;
  path: string[];
  value: string;
  from: string;
}

/** What nobody wrote and where it came from. */
export interface Lowered {
  produced: Record<string, Produced>;
  granted: Granted[];
  resources: Instance[];
  relations: Relation[];
}

/** What compile() answers for a project. */
export interface ProjectCompileResult extends Omit<CompileResult, "validations" | "views"> {
  validations: Omit<Validation, "context">[];
  views: ViewsResult;
  findings: Finding[];
  /** The documents the lowering wrote, by path. */
  loweredFiles: Record<string, string>;
  lowered: Lowered;
  /** The one name a drawing shows for each resource, by id. */
  names: Record<string, ResourceName>;
  resources: Instance[];
  scopes: Instance[];
  relations: Relation[];
}

/** One failed check on a resource, attributed to the field that failed it.
 *  `field` is the authored path (`["trigger","domains"]`); empty means the issue
 *  is about the resource as a whole. */
export interface FieldIssue {
  field: string[];
  message: string;
  /** Where a document that does not parse breaks; no field of it can be read. */
  file?: string;
  line?: number;
  column?: number;
}

/** One resource kind the DSL defines. `group` is the canonical key (the config
 *  directory); `name` is the declared singular, lowercased, accepted as an alias
 *  wherever a kind is named. `container` marks a kind whose instances hold
 *  resources of their own — read it rather than special-casing a kind by name. */
export interface Kind {
  name: string;
  group: string;
  container: boolean;
}

/** One resource's document as tcc serializes it: where it lives and its exact
 *  YAML. The path is the DSL's to decide — never assert one. */
export interface SerializedResource {
  path: string;
  yaml: string;
}

/** A repo-relative wasm error carrying the source position it was found at, so
 *  a caller attributes it to a file without substring-matching the message. */
/** A failure as the wasm reports it: what went wrong, and where when it knows. */
export interface LocatedFailure {
  error: string;
  file?: string;
  line?: number;
  column?: number;
  field?: string[];
}

export class TccError extends Error {
  constructor(
    message: string,
    readonly file?: string,
    readonly line?: number,
    readonly column?: number,
    /** The authored path of the value at fault, from its document. */
    readonly field?: string[],
  ) {
    super(message);
    this.name = "TccError";
  }
}

export interface TccGlobal {
  compile(fs: SyncFs, opts?: ViewsOptions): ProjectCompileResult | LocatedFailure;
  decompile(obj: unknown, fs: SyncFs): null | { error: string };
  /** The config JSON Schema (Draft 2020-12), generated from this wasm's own DSL. */
  schema(): Record<string, unknown> | { error: string };
  /** The kinds this DSL defines. Stateless, like schema(). */
  kinds(): Kind[] | { error: string };
  // Editable sessions (config lives in wasm; getters/setters address it by path).
  openSession(fs: SyncFs): number | { error: string };
  decompileSession(obj: unknown): number | { error: string };
  sessionGet(handle: number, resource: string[], field: string[]): unknown; // value | null(absent) | { error }
  sessionSet(handle: number, resource: string[], field: string[], value: unknown): null | { error: string };
  sessionCompile(handle: number, opts?: CompileOptions): CompileResult | { error: string };
  sessionViews(handle: number, opts?: ViewsOptions): ViewsResult | { error: string };
  sessionValidate(handle: number, opts?: CompileOptions): { validations: Validation[] } | { error: string };
  sessionValidateField(handle: number, resource: string[], field: string[], value: unknown): null | { error: string };
  sessionValidateResource(handle: number, resource: string[]): { issues: FieldIssue[] } | { error: string };
  sessionSerialize(handle: number, resource: string[]): SerializedResource | { error: string };
  sessionLocation(handle: number, resource: string[]): string | { error: string };
  sessionSetResource(handle: number, resource: string[], doc: Record<string, unknown>): null | { error: string };
  sessionSetResourceText(handle: number, resource: string[], yaml: string): null | { error: string };
  sessionMove(handle: number, from: string[], to: string[]): null | { error: string };
  sessionResourceAt(handle: number, path: string): string[] | null | { error: string };
  sessionKinds(handle: number): Kind[] | { error: string };
  sessionAddress(handle: number, kind: string, name: string, app?: string): string[] | { error: string };
  sessionNames(handle: number, kind: string, app?: string): string[] | { error: string };
  sessionExists(handle: number, resource: string[]): boolean | { error: string };
  sessionGenerate(handle: number, resource: string[], field: string[]): string | { error: string };
  sessionComplete(handle: number, resource: string[], field: string[], partial?: string): string[] | { error: string };
  sessionFieldAt(handle: number, resource: string[], line: number, column: number): string[] | { error: string };
  sessionSave(handle: number, fs: SyncFs): null | { error: string };
  // field omitted -> delete the whole resource; field given -> unset that one field.
  sessionDelete(handle: number, resource: string[], field?: string[]): null | { error: string };
  sessionList(handle: number, path: string[]): string[] | { error: string };
  sessionFork(handle: number): number | { error: string };
  sessionMerge(handle: number): null | { error: string };
  sessionClose(handle: number): null;
}

/**
 * SessionBinding is the async facade the generated Session/accessor classes call.
 * Field access is async so the API is uniform with compile/save and future-proofs
 * a Worker/Atomics move, even though the wasm calls are synchronous today.
 */
export interface SessionBinding {
  get(handle: number, resource: string[], field: string[]): Promise<unknown>;
  set(handle: number, resource: string[], field: string[], value: unknown): Promise<void>;
  delete(handle: number, resource: string[], field?: string[]): Promise<void>;
  list(handle: number, path: string[]): Promise<string[]>;
  compile(handle: number, opts?: CompileOptions): Promise<CompileResult>;
  views(handle: number, opts?: ViewsOptions): Promise<ViewsResult>;
  validate(handle: number, opts?: CompileOptions): Promise<Validation[]>;
  validateField(handle: number, resource: string[], field: string[], value: unknown): Promise<void>;
  validateResource(handle: number, resource: string[]): Promise<FieldIssue[]>;
  serialize(handle: number, resource: string[]): Promise<SerializedResource>;
  location(handle: number, resource: string[]): Promise<string>;
  setResource(handle: number, resource: string[], doc: Record<string, unknown>): Promise<void>;
  setResourceText(handle: number, resource: string[], yaml: string): Promise<void>;
  move(handle: number, from: string[], to: string[]): Promise<void>;
  resourceAt(handle: number, path: string): Promise<string[] | null>;
  kinds(handle: number): Promise<Kind[]>;
  address(handle: number, kind: string, name: string, app?: string): Promise<string[]>;
  names(handle: number, kind: string, app?: string): Promise<string[]>;
  exists(handle: number, resource: string[]): Promise<boolean>;
  generate(handle: number, resource: string[], field: string[]): Promise<string>;
  complete(handle: number, resource: string[], field: string[], partial?: string): Promise<string[]>;
  fieldAt(handle: number, resource: string[], line: number, column: number): Promise<string[]>;
  save(handle: number, fs: AsyncFs, dir: string): Promise<void>;
  fork(handle: number): Promise<number>;
  merge(handle: number): Promise<void>;
  close(handle: number): Promise<void>;
}

function orThrow<T>(r: T | { error: string }): T {
  if (r && typeof r === "object" && "error" in r) {
    const e = r as LocatedFailure;
    throw new TccError(e.error, e.file, e.line, e.column, e.field);
  }
  return r as T;
}

/** makeBinding adapts the synchronous wasm session functions to SessionBinding. */
export function makeBinding(tcc: TccGlobal): SessionBinding {
  return {
    async get(handle, resource, field) {
      return orThrow(tcc.sessionGet(handle, resource, field) as unknown | { error: string });
    },
    async set(handle, resource, field, value) {
      orThrow(tcc.sessionSet(handle, resource, field, value));
    },
    async delete(handle, resource, field) {
      orThrow(tcc.sessionDelete(handle, resource, field));
    },
    async list(handle, path) {
      return orThrow(tcc.sessionList(handle, path));
    },
    async compile(handle, opts) {
      return orThrow(tcc.sessionCompile(handle, opts));
    },
    async views(handle, opts) {
      return orThrow(tcc.sessionViews(handle, opts));
    },
    async validate(handle, opts) {
      return orThrow(tcc.sessionValidate(handle, opts)).validations;
    },
    async validateField(handle, resource, field, value) {
      orThrow(tcc.sessionValidateField(handle, resource, field, value));
    },
    async validateResource(handle, resource) {
      return orThrow(tcc.sessionValidateResource(handle, resource)).issues;
    },
    async serialize(handle, resource) {
      return orThrow(tcc.sessionSerialize(handle, resource));
    },
    async location(handle, resource) {
      return orThrow(tcc.sessionLocation(handle, resource));
    },
    async setResource(handle, resource, doc) {
      orThrow(tcc.sessionSetResource(handle, resource, doc));
    },
    async setResourceText(handle, resource, yaml) {
      orThrow(tcc.sessionSetResourceText(handle, resource, yaml));
    },
    async move(handle, from, to) {
      orThrow(tcc.sessionMove(handle, from, to));
    },
    async resourceAt(handle, path) {
      return orThrow(tcc.sessionResourceAt(handle, path));
    },
    async kinds(handle) {
      return orThrow(tcc.sessionKinds(handle));
    },
    async address(handle, kind, name, app) {
      return orThrow(tcc.sessionAddress(handle, kind, name, app));
    },
    async names(handle, kind, app) {
      return orThrow(tcc.sessionNames(handle, kind, app));
    },
    async exists(handle, resource) {
      return orThrow(tcc.sessionExists(handle, resource));
    },
    async generate(handle, resource, field) {
      return orThrow(tcc.sessionGenerate(handle, resource, field));
    },
    async complete(handle, resource, field, partial) {
      return orThrow(tcc.sessionComplete(handle, resource, field, partial));
    },
    async fieldAt(handle, resource, line, column) {
      return orThrow(tcc.sessionFieldAt(handle, resource, line, column));
    },
    async save(handle, fs, dir) {
      const sync = makeSyncFs();
      orThrow(tcc.sessionSave(handle, sync));
      await flush(fs, dir, sync.map, { prune: true }); // reflect deletions
    },
    async fork(handle) {
      return orThrow(tcc.sessionFork(handle));
    },
    async merge(handle) {
      orThrow(tcc.sessionMerge(handle));
    },
    async close(handle) {
      tcc.sessionClose(handle);
    },
  };
}

/** The wasm binary and its Go loader script. Required outside Node. */
export interface WasmAssets {
  /** Source of the Go-provided wasm_exec.js (defines globalThis.Go). */
  wasmExecSource: string;
  /** The tcc.wasm bytes. */
  wasmBytes: BufferSource;
}

let cached: TccGlobal | null = null;

/**
 * loadWasm instantiates the tcc module once per process and returns its entry
 * points. In Node the bundled assets are read from disk; in the browser pass the
 * assets explicitly (e.g. fetched wasm_exec.js text + tcc.wasm bytes).
 */
export async function loadWasm(assets?: WasmAssets): Promise<TccGlobal> {
  if (cached) return cached;

  const a = assets ?? (await defaultAssets());

  const g = globalThis as unknown as { Go?: new () => GoRuntime; tcc?: TccGlobal };
  if (!g.Go) {
    // wasm_exec.js assigns globalThis.Go when executed in global scope.
    (0, eval)(a.wasmExecSource);
  }
  const go = new g.Go!();
  const { instance } = await WebAssembly.instantiate(a.wasmBytes, go.importObject);
  // Runs main() up to its blocking select{}, registering globalThis.tcc. We do
  // not await the returned promise — it only resolves when the program exits.
  void go.run(instance);

  if (!g.tcc) throw new Error("tcc wasm did not register globalThis.tcc");
  cached = g.tcc;
  return cached;
}

interface GoRuntime {
  importObject: WebAssembly.Imports;
  run(instance: WebAssembly.Instance): Promise<void>;
}

async function defaultAssets(): Promise<WasmAssets> {
  const proc = (globalThis as { process?: { versions?: { node?: string } } }).process;
  if (!proc?.versions?.node) {
    throw new Error(
      "loadWasm: pass { wasmExecSource, wasmBytes } outside Node (e.g. fetch them in the browser)",
    );
  }
  const { readFile } = await import("node:fs/promises");
  const { fileURLToPath } = await import("node:url");
  const { dirname, resolve } = await import("node:path");
  const here = dirname(fileURLToPath(import.meta.url));
  const assets = resolve(here, "..", "assets");
  return {
    wasmExecSource: await readFile(resolve(assets, "wasm_exec.js"), "utf8"),
    wasmBytes: await readFile(resolve(assets, "tcc.wasm")),
  };
}
