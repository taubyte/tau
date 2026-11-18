// The vocabulary, browsable: every kind, what it is, the fields an author writes and
// what each one points at. All of it is read off tcc — kinds(), verbs() and the JSON
// Schema it generates — so a kind or a field added to the DSL shows up here unasked.
//
// The pane is kept and updated in place rather than rebuilt by paint(): a compile runs
// on every keystroke, and a filter that loses its caret or a list that jumps to the top
// each time is not something anyone can browse.
import type { Instance, Kind, KindVerbs } from "./wasm";
import { categoryOf, documentOf, fileOf } from "./graph";
import { kindIconMarkup } from "./icons";
import { esc } from "./render";

interface Condition {
  field: string;
  in: string[];
}

interface Field {
  /** The attribute's name, which ShowWhen and RequiredWhen address it by. */
  name: string;
  /** Where it is written; a segment `{a|b}` is a choice between keys. */
  path: string[];
  title: string;
  doc: string;
  type: string;
  scalar?: string;
  values?: string[];
  fallback?: unknown;
  pattern?: string;
  generated?: string;
  ref?: string;
  refFrom?: string;
  section: string;
  required: boolean;
  requiredWhen?: Condition;
  shownWhen?: Condition;
  /** Written only under this branch of the choice it sits in. */
  only?: string;
}

interface Node {
  seg: string;
  field?: Field;
  kids: Node[];
}

interface Section {
  id: string;
  title: string;
  description: string;
}

interface Entry {
  kind: Kind;
  /** A resource, written in a document of its own; otherwise a block of the project's. */
  resource: boolean;
  doc: string;
  sections: Section[];
  fields: Field[];
  /** The kinds this one may name in its access block, and what an entry there takes. */
  reaches: Map<string, Field[]>;
  /** Exactly one of these keys is written. */
  oneOf: string[][];
}

interface Link {
  kind: string;
  via: string[];
}

export interface VocabularyInput {
  kinds: Kind[];
  verbs: KindVerbs[];
  resources: Instance[];
}

type Json = Record<string, unknown>;

const root = document.createElement("div");
root.className = "vx";
const side = document.createElement("div");
side.className = "vx-side";
const filter = document.createElement("input");
filter.className = "vx-filter";
filter.type = "search";
filter.placeholder = "Filter kinds and fields   /";
filter.spellcheck = false;
const list = document.createElement("div");
list.className = "vx-list";
side.append(filter, list);
const body = document.createElement("div");
body.className = "vx-body";
root.append(side, body);

let input: VocabularyInput = { kinds: [], verbs: [], resources: [] };
let entries = new Map<string, Entry>();
let selected = "";
const opened = new Set<string>();

filter.addEventListener("input", () => {
  const shown = visibleKinds();
  if (shown.length && !shown.includes(selected)) selected = shown[0];
  draw();
});
filter.addEventListener("keydown", (e) => {
  const shown = visibleKinds();
  const at = shown.indexOf(selected);
  if (e.key === "ArrowDown" || e.key === "ArrowUp") {
    e.preventDefault();
    const next = shown[Math.min(shown.length - 1, Math.max(0, at + (e.key === "ArrowDown" ? 1 : -1)))];
    if (next) go(next);
  } else if (e.key === "Escape") {
    filter.value = "";
    draw();
  }
});
document.addEventListener("keydown", (e) => {
  if (e.key !== "/" || !root.isConnected) return;
  const t = e.target as HTMLElement | null;
  if (t && (t.closest("input, textarea") || t.closest(".monaco-editor"))) return;
  e.preventDefault();
  filter.focus();
  filter.select();
});
window.addEventListener("hashchange", () => {
  const k = fromHash();
  if (k && k !== selected && entries.has(k)) {
    selected = k;
    draw();
  }
});
root.addEventListener("click", (e) => {
  const t = (e.target as HTMLElement).closest<HTMLElement>("[data-kind], [data-open], [data-field], .vf");
  if (!t) return;
  if (t.dataset.kind) {
    go(t.dataset.kind);
  } else if (t.dataset.open) {
    window.dispatchEvent(new CustomEvent("tcc-open", { detail: t.dataset.open }));
  } else if (t.dataset.field) {
    const row = body.querySelector<HTMLElement>(`.vf[data-name="${CSS.escape(t.dataset.field)}"]`);
    if (row) {
      row.scrollIntoView({ block: "center", behavior: "smooth" });
      row.classList.remove("flash");
      requestAnimationFrame(() => row.classList.add("flash"));
    }
  } else if (t.classList.contains("vf")) {
    const key = `${selected}:${t.dataset.name}`;
    if (opened.has(key)) opened.delete(key);
    else opened.add(key);
    t.classList.toggle("open");
  }
});

/** The pane, current with input. The same element every time. */
export function vocabularyPane(next: VocabularyInput): HTMLElement {
  if (next.kinds !== input.kinds) {
    entries = readEntries(next.kinds);
    selected = fromHash() ?? (entries.has(selected) ? selected : (next.kinds[0]?.group ?? ""));
  }
  input = next;
  draw();
  return root;
}

function fromHash(): string | null {
  const m = /^#vocabulary\/(.+)$/.exec(location.hash);
  return m ? decodeURIComponent(m[1]) : null;
}

function go(kind: string): void {
  if (!entries.has(kind)) return;
  selected = kind;
  history.pushState(null, "", `#vocabulary/${encodeURIComponent(kind)}`);
  body.scrollTop = 0;
  draw();
  list.querySelector(".vk.on")?.scrollIntoView({ block: "nearest" });
}

function term(): string {
  return filter.value.trim().toLowerCase();
}

function fieldMatches(f: Field, q: string): boolean {
  return (
    f.path.join("/").toLowerCase().includes(q) ||
    f.title.toLowerCase().includes(q) ||
    f.doc.toLowerCase().includes(q)
  );
}

function matching(e: Entry, q: string): { kind: boolean; fields: number } {
  if (!q) return { kind: true, fields: 0 };
  const kind = e.kind.group.includes(q) || e.doc.toLowerCase().includes(q);
  return { kind, fields: [...e.fields, ...accessEntryOf(e.kind.group)].filter((f) => fieldMatches(f, q)).length };
}

function visibleKinds(): string[] {
  const q = term();
  return input.kinds
    .map((k) => k.group)
    .filter((g) => {
      const m = matching(entries.get(g)!, q);
      return m.kind || m.fields > 0;
    });
}

function draw(): void {
  const keep = { list: list.scrollTop, body: body.scrollTop };
  list.innerHTML = listMarkup();
  body.innerHTML = detailMarkup();
  list.scrollTop = keep.list;
  body.scrollTop = keep.body;
}

function listMarkup(): string {
  const q = term();
  const byCategory = new Map<string, Kind[]>();
  for (const k of input.kinds) {
    const m = matching(entries.get(k.group)!, q);
    if (!m.kind && m.fields === 0) continue;
    const c = k.category || "other";
    byCategory.set(c, [...(byCategory.get(c) ?? []), k]);
  }
  if (byCategory.size === 0) return `<p class="hint vx-none">Nothing matches “${esc(filter.value)}”.</p>`;
  let html = "";
  for (const [category, kinds] of byCategory) {
    html += `<div class="vx-cat">${esc(category)}</div>`;
    for (const k of kinds) {
      const m = matching(entries.get(k.group)!, q);
      html += `<button class="vk ${categoryOf(k.group)}${k.group === selected ? " on" : ""}" data-kind="${esc(k.group)}">${kindIconMarkup(k.icon, 14)}<span>${esc(k.group)}</span>${
        q && m.fields ? `<em>${m.fields}</em>` : k.container ? `<em class="scope">scope</em>` : ""
      }</button>`;
    }
  }
  return html;
}

function detailMarkup(): string {
  const e = entries.get(selected);
  if (!e) return `<p class="hint">No kind selected.</p>`;
  const k = e.kind;
  const q = term();
  const cat = categoryOf(k.group);
  const verbs = input.verbs.find((v) => v.kind === k.group)?.verbs ?? [];
  const here = input.resources.filter((r) => r.kind === k.group);
  const out = linksOut(e);
  const into = linksIn(k.group);
  const reachedBy = [...entries.values()].filter((x) => x.reaches.has(k.group)).map((x) => x.kind.group);
  const entry = accessEntryOf(k.group);

  let html = `<header class="vx-head ${cat}">
    <div class="vx-title">${kindIconMarkup(k.icon, 22)}<h2>${esc(k.group)}</h2>
      <span class="chip ${cat}">${esc(k.category || "other")}</span>${k.container ? `<span class="tag">scope</span>` : ""}</div>
    <p>${esc(e.doc)}</p>
    <div class="vx-meta"><span>${
      e.resource ? `authored at <code>${esc(documentOf(k.group, k.container))}</code>` : "a block of the project's own document"
    }</span>${
      (k.reach ?? []).length ? `<span>reached ${(k.reach ?? []).map((r) => (r === "route" ? "by a gateway route" : "through an access block")).join(" and ")}</span>` : ""
    }</div>
  </header>`;

  html += `<div class="vx-cards">`;
  if (e.resource) html += card(
    "verbs",
    "what another resource may ask of it",
    verbs.length
      ? verbs
          .map(
            (v) =>
              `<span class="verb ${esc(v.effect)}" title="${esc(v.effect)}${v.delivered ? ", delivered: the platform hands the work over" : ""}">${esc(v.name)}</span>`,
          )
          .join("")
      : `<span class="hint">Nothing reaches a ${esc(k.group)} by access, and that absence is the statement.</span>`,
  );
  if (e.resource) html += card(
    "in this project",
    here.length ? `${here.length}` : "",
    here.length
      ? here
          .map((r) => {
            const path = fileOf({ kind: r.kind, name: r.name, scope: r.scope });
            return `<button class="inst" data-open="${esc(r.id)}" title="show ${esc(path)}">${esc(r.scope ? `${r.scope}/` : "")}<b>${esc(r.name)}</b></button>`;
          })
          .join("")
      : `<span class="hint">None yet.</span>`,
  );
  if (out.length) html += card("points at", "kinds its fields name", chips(out));
  if (into.length) html += card("named by", "kinds whose fields name it", chips(into));
  const declarers = [...entries.values()].filter((x) => x.reaches.size).map((x) => x.kind.group);
  const targets = [...entries.values()].filter((x) => accessEntryOf(x.kind.group).length).map((x) => x.kind.group);
  if (e.reaches.size) {
    html += card("may act on", "kinds its access block can name", every([...e.reaches.keys()], targets, "every kind an access block can name"));
  }
  if (reachedBy.length) {
    html += card("acted on by", "kinds whose access block can name it", every(reachedBy, declarers, "every kind that has an access block"));
  }
  html += `</div>`;

  if (e.oneOf.length) {
    html += `<div class="vx-oneof">${e.oneOf
      .map((keys) => `Write exactly one of ${keys.map((x) => `<code>${esc(x)}</code>`).join(" or ")}.`)
      .join(" ")}</div>`;
  }

  if (entry.length) {
    html += sectionMarkup(
      "In an access block",
      `what a resource writes under ${k.group}: <label> to act on one`,
      entry,
      true,
      q,
    );
  }
  const shared = sharedFields();
  for (const s of e.sections) {
    const fields = e.fields.filter((f) => f.section === s.id && !shared.has(f.name));
    if (fields.length) html += sectionMarkup(s.title, s.description, fields, true, q);
  }
  const common = e.fields.filter((f) => shared.has(f.name));
  if (common.length) {
    const open = q !== "" && common.some((f) => fieldMatches(f, q));
    html += sectionMarkup("Every kind", common.map((f) => f.name).join(", "), common, open, q);
  }
  return html;
}

function sectionMarkup(title: string, sub: string, fields: Field[], open: boolean, q: string): string {
  return `<details class="vs"${open ? " open" : ""}><summary class="vs-head"><h3>${esc(title)}</h3><span>${esc(sub)}</span></summary>${treeOf(
    fields,
  )
    .kids.map((n) => nodeMarkup(n, q))
    .join("")}</details>`;
}

// THE FIELDS AS THEY ARE WRITTEN: one node per key, nested as the yaml nests.
function treeOf(fields: Field[]): Node {
  const root: Node = { seg: "", kids: [] };
  for (const f of fields) {
    let at = root;
    for (const seg of f.path) {
      let next = at.kids.find((k) => k.seg === seg);
      if (!next) {
        next = { seg, kids: [] };
        at.kids.push(next);
      }
      at = next;
    }
    at.field = f;
  }
  foldChoices(root);
  return root;
}

const choice = (seg: string) => /^\{(.*)\}$/.exec(seg)?.[1].split("|");

// A key written as one branch of a choice sits where the choice does, so it is drawn
// under the choice and marked as that branch's.
function foldChoices(n: Node): void {
  for (const c of n.kids.filter((k) => choice(k.seg))) {
    for (const branch of n.kids.filter((k) => choice(c.seg)!.includes(k.seg))) {
      n.kids = n.kids.filter((k) => k !== branch);
      mark(branch, branch.seg);
      if (branch.field) c.kids.push(branch);
      else merge(c, branch);
    }
  }
  for (const k of n.kids) foldChoices(k);
}

function mark(n: Node, branch: string): void {
  if (n.field && !n.field.only) n.field.only = branch;
  for (const k of n.kids) mark(k, branch);
}

function merge(into: Node, from: Node): void {
  for (const k of from.kids) {
    const same = into.kids.find((x) => x.seg === k.seg);
    if (!same) {
      into.kids.push(k);
      continue;
    }
    same.field ??= k.field;
    merge(same, k);
  }
}

// `under` is the branch an enclosing node already says these keys are written under.
function nodeMarkup(n: Node, q: string, under = ""): string {
  const inner = kidsMarkup(n, q, under);
  const kids = inner ? `<div class="vt-kids">${inner}</div>` : "";
  if (n.field) return `<div class="vt">${fieldMarkup(n.field, q, segMarkup(n.seg), under)}${kids}</div>`;
  return `<details class="vt" open><summary class="vt-label">${segMarkup(n.seg)}</summary>${kids}</details>`;
}

// Under a choice, the keys only one branch takes are drawn inside that branch.
function kidsMarkup(n: Node, q: string, under: string): string {
  const alts = choice(n.seg);
  if (!alts) return n.kids.map((k) => nodeMarkup(k, q, under)).join("");
  const common = n.kids.filter((k) => !alts.includes(branchOf(k)));
  let html = common.map((k) => nodeMarkup(k, q, under)).join("");
  for (const a of alts) {
    const mine = n.kids.filter((k) => branchOf(k) === a);
    if (!mine.length) continue;
    html += `<details class="vt" open><summary class="vt-label"><span class="seg">${esc(a)}</span><span class="vt-hint">branch</span></summary><div class="vt-kids">${mine
      .map((k) => nodeMarkup(k, q, a))
      .join("")}</div></details>`;
  }
  return html;
}

function branchOf(n: Node): string {
  const all = fieldsUnder(n).map((f) => f.only ?? "");
  return all.length && all.every((b) => b === all[0]) ? all[0] : "";
}

function fieldsUnder(n: Node): Field[] {
  return [...(n.field ? [n.field] : []), ...n.kids.flatMap(fieldsUnder)];
}

function segMarkup(seg: string): string {
  const alts = choice(seg);
  if (alts) return `<span class="alt">${alts.map((a) => `<i>${esc(a)}</i>`).join("")}</span><span class="vt-hint">one of</span>`;
  if (seg === "<name>") return `<span class="ph">&lt;name&gt;</span><span class="vt-hint">one per name</span>`;
  if (seg.endsWith("[]")) return `<span class="seg">${esc(seg.slice(0, -2))}</span><span class="vt-hint">an ordered list</span>`;
  return `<span class="seg">${esc(seg)}</span>`;
}

// What every kind has says nothing about this one, so it is folded away at the end.
function sharedFields(): Set<string> {
  const all = [...entries.values()].filter((e) => e.resource);
  return new Set(
    (all[0]?.fields ?? []).map((f) => f.name).filter((n) => all.every((e) => e.fields.some((f) => f.name === n))),
  );
}

// What an access block's entry naming this kind takes. Every kind that may name it
// declares the same entry, so the first one says it.
function accessEntryOf(kind: string): Field[] {
  for (const e of entries.values()) {
    const fields = e.reaches.get(kind);
    if (fields) return fields;
  }
  return [];
}

function card(title: string, sub: string, inner: string): string {
  return `<div class="vc"><h4>${esc(title)}${sub ? ` <span>${esc(sub)}</span>` : ""}</h4><div class="vc-in">${inner}</div></div>`;
}

// A list holding every member of the set it is drawn from says only that.
function every(kinds: string[], of: string[], said: string): string {
  if (kinds.length > 1 && of.every((k) => kinds.includes(k))) return `<span class="hint">${esc(said)} (${kinds.length})</span>`;
  return chips(kinds.map((kind) => ({ kind, via: [] })));
}

function chips(links: Link[]): string {
  if (!links.length) return `<span class="hint">None.</span>`;
  return links
    .map((l) => {
      const k = entries.get(l.kind)?.kind;
      const title = l.via.length ? `through ${l.via.join(", ")}` : l.kind;
      return `<button class="kchip ${categoryOf(l.kind)}" data-kind="${esc(l.kind)}" title="${esc(title)}">${k ? kindIconMarkup(k.icon, 12) : ""}${esc(l.kind)}</button>`;
    })
    .join("");
}

function fieldMarkup(f: Field, q: string, label: string, under: string): string {
  const hit = q !== "" && fieldMatches(f, q);
  const open = opened.has(`${selected}:${f.name}`) || hit;
  const badges: string[] = [];
  badges.push(`<span class="b type">${esc(f.scalar ?? f.type)}</span>`);
  if (f.only && f.only !== under) badges.push(`<span class="b">only under <code>${esc(f.only)}</code></span>`);
  if (f.required) badges.push(`<span class="b req">required</span>`);
  if (f.requiredWhen) badges.push(when("required when", f.requiredWhen, "req"));
  if (f.shownWhen) badges.push(when("only when", f.shownWhen, ""));
  if (f.generated) badges.push(`<span class="b">${esc(f.generated)}, generated</span>`);
  if (f.fallback !== undefined) badges.push(`<span class="b">default <code>${esc(String(f.fallback))}</code></span>`);
  if (f.values) badges.push(`<span class="b vals">${f.values.map((v) => `<code>${esc(v)}</code>`).join("")}</span>`);
  if (f.ref) {
    const k = entries.get(f.ref)?.kind;
    badges.push(`<button class="kchip ${categoryOf(f.ref)}" data-kind="${esc(f.ref)}">→ ${k ? kindIconMarkup(k.icon, 11) : ""}${esc(f.ref)}</button>`);
  }
  if (f.refFrom) badges.push(`<button class="b link" data-field="${esc(f.refFrom)}">→ the kind <code>${esc(f.refFrom)}</code> names</button>`);
  return `<div class="vf${open ? " open" : ""}${hit ? " hit" : ""}" data-name="${esc(f.name)}">
    <div class="vf-row"><span class="vf-key">${label}</span><span class="vf-title">${esc(f.title)}</span><span class="vf-badges">${badges.join("")}</span></div>
    ${f.doc ? `<p class="vf-doc">${esc(f.doc)}</p>` : ""}
  </div>`;
}

function when(label: string, c: Condition, cls: string): string {
  return `<button class="b link ${cls}" data-field="${esc(c.field)}">${esc(label)} <code>${esc(c.field)}</code> is ${c.in.map((v) => `<code>${esc(v)}</code>`).join(" or ")}</button>`;
}

function linksOut(e: Entry): Link[] {
  const by = new Map<string, string[]>();
  for (const f of e.fields) {
    if (!f.ref) continue;
    by.set(f.ref, [...(by.get(f.ref) ?? []), f.name]);
  }
  return [...by].map(([kind, via]) => ({ kind, via }));
}

function linksIn(kind: string): Link[] {
  const out: Link[] = [];
  for (const e of entries.values()) {
    const via = e.fields.filter((f) => f.ref === kind).map((f) => f.name);
    if (via.length) out.push({ kind: e.kind.group, via });
  }
  return out;
}

// READING THE SCHEMA. Shape-agnostic: a field is wherever a property is not an object
// of further properties, a list of objects or a map of them, and x-tau-path, where the
// schema gives one, is where it is written.
let parsed: Json | null = null;

function schema(): Json {
  if (!parsed) parsed = (window.tcc?.schema() ?? {}) as Json;
  return parsed;
}

function readEntries(kinds: Kind[]): Map<string, Entry> {
  const s = schema();
  const props = (s.properties ?? {}) as Json;
  const defs = (s.$defs ?? {}) as Json;
  const out = new Map<string, Entry>();
  for (const k of kinds) {
    const each = (props[k.group] as Json | undefined)?.additionalProperties as Json | undefined;
    const def = (typeof each?.$ref === "string" ? defs[each.$ref.split("/").pop()!] : each?.properties ? each : undefined) as
      | Json
      | undefined;
    if (!def) {
      out.set(k.group, { kind: k, resource: false, doc: k.doc, sections: [], fields: [], reaches: new Map(), oneOf: [] });
      continue;
    }
    const fields: Field[] = [];
    const reaches = new Map<string, Field[]>();
    walk((def.properties ?? {}) as Json, [], new Set((def.required as string[]) ?? []), fields, reaches);
    const sections = ((def["x-tau-sections"] as Section[]) ?? []).slice();
    if (fields.some((f) => !sections.some((x) => x.id === f.section))) {
      sections.push({ id: "", title: "Other", description: "" });
    }
    out.set(k.group, {
      kind: k,
      resource: typeof each?.$ref === "string",
      doc: (def.description as string) || k.doc,
      sections,
      fields,
      reaches,
      oneOf: oneOfKeys(def),
    });
  }
  return out;
}

function walk(props: Json, at: string[], required: Set<string>, out: Field[], reaches: Map<string, Field[]>): void {
  for (const [key, raw] of Object.entries(props)) {
    const p = raw as Json;
    const name = [...at, key]
      .filter((x) => x !== "<name>")
      .map((x) => x.replace(/\[\]$/, ""))
      .join("/");
    if (typeof p["x-tau-path"] === "string") {
      out.push(field(key, (p["x-tau-path"] as string).split("/"), p, required.has(key)));
      continue;
    }
    if (p.properties) {
      walk(p.properties as Json, [...at, key], new Set((p.required as string[]) ?? []), out, reaches);
      continue;
    }
    const items = p.items as Json | undefined;
    if (p.type === "array" && items?.properties) {
      walk(items.properties as Json, [...at, `${key}[]`], new Set((items.required as string[]) ?? []), out, reaches);
      continue;
    }
    const each = p.additionalProperties as Json | undefined;
    if (each?.properties) {
      const inner = leafSections(each.properties as Json);
      if (inner.length && inner.every((x) => x === "access")) {
        const fields: Field[] = [];
        walk(each.properties as Json, [key, "<name>"], new Set((each.required as string[]) ?? []), fields, new Map());
        reaches.set(key, fields);
        continue;
      }
      walk(each.properties as Json, [...at, key, "<name>"], new Set((each.required as string[]) ?? []), out, reaches);
      continue;
    }
    if (p.type === "object" && !p.properties && !each) continue;
    out.push(field(name, [...at, key], p, required.has(key)));
  }
}

function leafSections(props: Json): unknown[] {
  return Object.values(props).flatMap((raw) => {
    const p = raw as Json;
    const inner = (p.properties ?? (p.items as Json | undefined)?.properties ?? (p.additionalProperties as Json | undefined)?.properties) as
      | Json
      | undefined;
    return inner ? leafSections(inner) : [p["x-tau-section"]];
  });
}

function field(name: string, path: string[], p: Json, required: boolean): Field {
  const ref = p["x-tau-ref"] as Json | undefined;
  const items = p.items as Json | undefined;
  return {
    name,
    path,
    title: (p.title as string) ?? "",
    doc: (p.description as string) ?? "",
    type: p.type === "array" ? `list of ${(items?.type as string) ?? "values"}` : ((p.type as string) ?? "value"),
    scalar: p["x-tau-scalar"] as string | undefined,
    values: p.enum as string[] | undefined,
    fallback: p.default,
    pattern: p.pattern as string | undefined,
    generated: p["x-tau-generated"] as string | undefined,
    ref: (ref?.group as string) || undefined,
    refFrom: (ref?.["kind-from"] as string) || undefined,
    section: (p["x-tau-section"] as string) ?? "",
    required: required || p["x-tau-required"] === true,
    requiredWhen: p["x-tau-required-when"] as Condition | undefined,
    shownWhen: p["x-tau-show-when"] as Condition | undefined,
  };
}

// A top-level allOf of oneOf branches, each requiring one key: the keys a resource must
// write exactly one of. Branches that reach deeper are choices x-tau-path already shows.
function oneOfKeys(def: Json): string[][] {
  const out: string[][] = [];
  for (const part of (def.allOf as Json[]) ?? []) {
    const branches = (part.oneOf as Json[]) ?? [];
    const keys = branches.map((b) => {
      const req = b.required as string[] | undefined;
      return !b.properties && req?.length === 1 ? req[0] : null;
    });
    if (keys.length > 1 && keys.every((x) => x !== null)) out.push(keys as string[]);
  }
  return out;
}
