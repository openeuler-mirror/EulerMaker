import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { compileScript, parse } from "@vue/compiler-sfc";
import ts from "typescript";
import * as Vue from "vue";

function loadModule(source, imports = {}) {
  const { outputText } = ts.transpileModule(source, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
  });
  const exports = {};
  new Function("require", "exports", outputText)(name => imports[name] || {}, exports);
  return exports;
}

const read = path => readFileSync(new URL("../src/" + path, import.meta.url), "utf8");
const api = loadModule(read("api.ts"));
const source = read("utils/buildResult.ts");
const { isPublishedBuild, summarizeBuildResult } = loadModule(source);
const panel = compileScript(parse(read("components/BuildResultPanel.vue")).descriptor, { id: "build-result" });

function setup(...responses) {
  const calls = [];
  const signal = new AbortController().signal;
  const request = async (path, init) => {
    assert.equal(init.signal, signal);
    calls.push(new URL(path, "https://example.com"));
    const response = responses.shift();
    if (response instanceof Error) throw response;
    return response;
  };
  const { loadBuildResult } = loadModule(source, { "@/api": { ...api, request } });
  return { calls, load: name => loadBuildResult("project", "aarch64", signal, name) };
}

const release = name => ({ items: [{ metadata: { name } }] });
const empty = { status: { specResults: {} } };
const missing = new api.ApiError(404, "not found");

test("latest release is selected by architecture without reading historical BuildInfo", async () => {
  const { calls, load } = setup(release("latest"), empty);
  assert.deepEqual(await load(), { name: "latest", entries: {} });
  assert.deepEqual(calls.map(call => call.pathname), [
    "/apis/ebs/v1/projects/project/builds",
    "/apis/ebs/v1/projects/project/buildresults/latest",
  ]);
  assert.deepEqual(Object.fromEntries(calls[0].searchParams), {
    limit: "1", labelSelector: "ebs.io/target-arch=aarch64", includeFields: "metadata.name",
    fieldSelector: "status.phase=Success,status.stage=publish,metadata.deletionTimestamp=null",
  });
  assert.equal(calls[1].searchParams.get("includeFields"), "status.specResults");
});

test("a pinned release never falls back to the latest release", async () => {
  const { calls, load } = setup(missing);
  assert.deepEqual(await load("old"), { name: "old", entries: null });
  assert.deepEqual(calls.map(call => call.pathname), ["/apis/ebs/v1/projects/project/buildresults/old"]);
});

test("deletion during lookup follows rollback or unpublish, and legacy releases remain distinct", async () => {
  assert.equal(await setup({ items: [] }).load(), null);
  assert.equal(await setup(release("last"), missing, { items: [] }).load(), null);
  assert.deepEqual(await setup(release("new"), missing, release("old"), empty).load(), { name: "old", entries: {} });
  assert.deepEqual(await setup(release("old"), missing, release("old")).load(), { name: "old", entries: null });
});

test("query failures and malformed results are not reported as missing or empty", async () => {
  await assert.rejects(setup(missing).load(), { status: 404 });
  for (const status of [401, 502, 503]) {
    await assert.rejects(setup(release("latest"), new api.ApiError(status)).load(), { status });
  }
  await assert.rejects(setup(release("latest"), { status: {} }).load(), /Invalid BuildResult/);
});

test("only published builds offer cumulative results in history", () => {
  const build = { metadata: { name: "a" }, status: { phase: "Success", stage: "publish" } };
  assert.equal(isPublishedBuild(build), true);
  for (const change of [
    { metadata: { name: "a", deletionTimestamp: "now" } }, { spec: { buildType: "single" } },
    { spec: { publish: false } }, { status: { phase: "Success", stage: "build" } },
    { status: { phase: "Failed", stage: "publish" } },
  ]) assert.equal(isPublishedBuild({ ...build, ...change }), false);
});

test("summary preserves sibling Spec keys and ignores repository failures", () => {
  const { specs, ...counts } = summarizeBuildResult({
    "gcc/gcc.spec": "Succeeded", "gcc/cpp.spec": "InstallFailed", "gcc/other.spec": "ArchUnsupported",
    "rpm/rpm.spec": "BuildFailed", "bash/bash.spec": "RpmDependsMissing", "lib/lib.spec": "PrepareFailed",
    "test/": "PrepareFailed",
  });
  assert.deepEqual(counts, { succeeded: 1, failed: 4, unsupported: 1 });
  assert.equal(specs.length, 6);
  assert.deepEqual(summarizeBuildResult({ "test/": "PrepareFailed" }), summarizeBuildResult({}));
  assert.deepEqual(specs[1], { key: "gcc/cpp.spec", phase: "InstallFailed" });
  assert.equal(specs[2].key, "gcc/gcc.spec");
});

function setupPanel(t, options = {}) {
  const calls = [];
  const loadBuildResult = (project, arch, signal, buildName) => new Promise((resolve, reject) => {
    calls.push({ arch, buildName, signal, resolve, reject });
  });
  const component = loadModule(panel.content, {
    vue: Vue, "vue-i18n": { useI18n: () => ({ t: key => key }) },
    "@/utils/buildResult": { loadBuildResult, summarizeBuildResult },
  }).default;
  const props = Vue.reactive({ project: "demo", arches: ["x86_64", "aarch64"], refreshKey: 0, ...options });
  const scope = Vue.effectScope();
  t.after(() => scope.stop());
  const view = scope.run(() => Vue.proxyRefs(component.setup(props, { expose() {} })));
  return { view, props, calls };
}

test("overview loads all architectures independently and drills down without refetching", async t => {
  const { view, calls, props } = setupPanel(t);
  assert.deepEqual(calls.map(call => call.arch), ["x86_64", "aarch64"]);
  assert.equal(view.detail, undefined);
  const entries = Object.fromEntries(Array.from({ length: 25 }, (_, i) => [`repo/${i}.spec`, "Succeeded"]));
  entries["repo/failed.spec"] = "InstallFailed";
  entries["other/"] = "BuildFailed";
  calls[1].resolve({ name: "arm", entries });
  await Vue.nextTick();
  assert.equal(view.results[0].loading, true);
  assert.equal(view.results[1].summary.succeeded, 25);
  assert.equal(view.results[1].summary.failed, 1);
  view.chosenArch = "aarch64";
  await Vue.nextTick();
  assert.equal(view.detail.name, "arm");
  assert.equal(view.visibleRows.length, 20);
  view.page = 2;
  assert.equal(view.visibleRows.length, 6);
  view.search = " REPO/ ";
  view.phase = "InstallFailed";
  calls[0].resolve({ name: "x86", entries: { "gcc/gcc.spec": "ArchUnsupported" } });
  await Vue.nextTick();
  assert.equal(view.page, 1);
  assert.deepEqual(view.visibleRows, [{ key: "repo/failed.spec", phase: "InstallFailed" }]);
  assert.deepEqual(view.phaseOptions.map(option => option.value), ["", "InstallFailed", "Succeeded"]);
  view.chosenArch = "";
  await Vue.nextTick();
  assert.equal(view.detail, undefined);
  assert.equal(view.results[0].summary.unsupported, 1);
  view.chosenArch = "x86_64";
  props.arches = [...props.arches];
  await Vue.nextTick();
  assert.deepEqual(view.visibleRows, [{ key: "gcc/gcc.spec", phase: "ArchUnsupported" }]);
  assert.equal(calls.length, 2);
  view.refresh();
  assert.deepEqual(calls.slice(2).map(call => call.arch), ["x86_64"]);
});

test("empty, unpublished, legacy and failed architectures are distinct and retry is isolated", async t => {
  const { view, calls } = setupPanel(t, { arches: ["a", "b", "c", "d"] });
  calls[0].resolve({ name: "a", entries: { "repo/": "PrepareFailed" } });
  calls[1].resolve(null);
  calls[2].resolve({ name: "c", entries: null });
  calls[3].reject(new Error("unavailable"));
  await Vue.nextTick();
  assert.deepEqual(view.results.map(item => item.message), [
    "project.buildResultEmpty", "project.buildResultUnpublished", "project.buildResultMissing", "project.buildResultError",
  ]);
  const retry = view.load(view.results[3]);
  assert.deepEqual(calls.slice(4).map(call => call.arch), ["d"]);
  calls[4].resolve({ name: "d", entries: { "repo/a.spec": "Succeeded" } });
  await retry;
  assert.equal(view.results[3].summary.succeeded, 1);
});

test("deletion refresh cancels stale responses and removal of the selected architecture restores overview", async t => {
  const { view, calls, props } = setupPanel(t);
  props.refreshKey++;
  await Vue.nextTick();
  assert.ok(calls.slice(0, 2).every(call => call.signal.aborted));
  assert.deepEqual(calls.slice(2).map(call => call.arch), ["x86_64", "aarch64"]);
  calls[2].resolve(null);
  calls[0].resolve({ name: "deleted", entries: { "repo/a.spec": "Succeeded" } });
  await Vue.nextTick();
  assert.equal(view.results[0].message, "project.buildResultUnpublished");
  view.chosenArch = "x86_64";
  props.arches = ["aarch64"];
  await Vue.nextTick();
  assert.equal(view.detail, undefined);
  assert.equal(view.results[0].arch, "aarch64");
  props.arches = [];
  await Vue.nextTick();
  assert.equal(view.results.length, 0);
  assert.equal(calls.length, 5);
});

test("a pinned release opens its own details directly", async t => {
  const { view, calls } = setupPanel(t, { buildName: "pinned", arches: ["aarch64"] });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].buildName, "pinned");
  calls[0].resolve({ name: "pinned", entries: { "rpm/rpm.spec": "Succeeded" } });
  await Vue.nextTick();
  assert.equal(view.detail.name, "pinned");
  assert.equal(view.visibleRows[0].key, "rpm/rpm.spec");
});
