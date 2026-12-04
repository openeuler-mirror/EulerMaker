import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import ts from "typescript";

const source = readFileSync(new URL("../src/utils/projectList.ts", import.meta.url), "utf8");
const { outputText } = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.ESNext } });
const { filterProjects } = await import("data:text/javascript;base64," + Buffer.from(outputText).toString("base64"));
const project = (name, distro, date = "2026-01-01") => ({ metadata: { name, creationTimestamp: date }, spec: { distro } });
const names = items => items.map(item => item.metadata.name);

test("name sorting uses metadata names, natural order, and does not mutate input", () => {
  const items = [project("project10", "sp4"), project("project2", "sp5")];
  items[0].spec.displayName = "AAA";
  assert.deepEqual(names(filterProjects(items, "", "", "asc")), ["project2", "project10"]);
  assert.deepEqual(names(filterProjects(items, "", "", "desc")), ["project10", "project2"]);
  assert.deepEqual(names(items), ["project10", "project2"]);
});

test("distribution and search combine before pagination, including matches beyond the first page", () => {
  const items = Array.from({ length: 25 }, (_, i) => project(`pkg${i}`, i === 24 ? "sp5" : "sp4"));
  items[24].spec.description = "Target Package";
  assert.deepEqual(names(filterProjects(items, " TARGET ", "sp5", "asc").slice(0, 20)), ["pkg24"]);
  assert.equal(filterProjects(items, "target", "sp4", "asc").length, 0);
  assert.equal(filterProjects(items, "", "", "asc").length, 25);
});

test("default ordering is newest first with deterministic name ties and missing fields", () => {
  const items = [project("b", "sp4"), {}, project("a", "sp4"), project("c", "sp5", "2026-02-01")];
  assert.deepEqual(filterProjects(items, "", "", "created").map(p => p.metadata?.name), ["c", "a", "b", undefined]);
  assert.equal(filterProjects(items, "", "sp5", "created").length, 1);
});
