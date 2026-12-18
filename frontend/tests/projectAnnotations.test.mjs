import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { compile } from "@vue/compiler-dom";
import { renderToString } from "@vue/server-renderer";
import * as Vue from "vue";
import ts from "typescript";

const read = path => readFileSync(new URL(path, import.meta.url), "utf8");
const transpile = code => ts.transpileModule(code, { compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext } }).outputText;
const moduleURL = code => "data:text/javascript;base64," + Buffer.from(transpile(code)).toString("base64");
const helpers = await import(moduleURL(read("../src/utils/projectAnnotations.ts")));
const PROJECT_MEMBER_PREFIX = "ebs.io/member-user.";
const source = read("../src/components/ProjectAnnotations.vue");
const script = source.match(/<script setup lang="ts">([\s\S]*?)<\/script>/)[1].replace(/^import .*;\n/gm, "");
const render = new Function("Vue", compile(source.slice(10, source.indexOf("\n</template>")), { mode: "function", prefixIdentifiers: true }).code)(Vue);

function setup(role = "ops", username = "owner") {
  const project = Vue.reactive({ metadata: { name: "demo", uid: "uid-a", resourceVersion: "1", labels: {
    [PROJECT_MEMBER_PREFIX + "owner"]: "owner",
  }, annotations: { "ebs.io/artifacts": "default", pool: "old", remove: "me",
  } } });
  const current = JSON.parse(JSON.stringify(project));
  current.metadata.resourceVersion = "2";
  current.metadata.annotations.zone = "concurrent";
  const calls = [], events = [];
  let dispose;
  const dependencies = {
    computed: Vue.computed, ref: Vue.ref, defineProps: () => ({ project }), defineEmits: () => (...event) => events.push(event),
    onBeforeUnmount: callback => { dispose = callback; }, useI18n: () => ({ t: key => key }),
    useSessionStore: () => ({ role, session: { identity: { name: username } } }),
    ...helpers, PROJECT_MEMBER_PREFIX, errorTranslationKey: error => error.key || "project.annotationsFailed",
    request: async (path, options) => {
      calls.push({ path, options });
      if (dependencies.failure && options?.method === "PATCH") throw dependencies.failure;
      return current;
    },
  };
  const state = new Function(...Object.keys(dependencies), transpile(script) + "\nreturn { t, session, artifactRowLocked, canEdit, entries, editing, saving, errorKey, rows, startEditing, save };")(...Object.values(dependencies));
  const html = () => renderToString(Vue.createSSRApp({ setup: () => state, render }));
  const edit = () => { state.startEditing(); state.rows.value.find(row => row.key === "pool").value = "gating"; };
  return { project, current, state, calls, events, html, edit, dependencies, dispose: () => dispose() };
}


test("annotations are visible and only owners can edit", async () => {
  for (const role of ["user", "ops", "admin"]) {
    const owner = setup(role); owner.state.startEditing();
    assert.equal(owner.state.editing.value, true);
    assert.match(await owner.html(), /textarea/);
    const other = setup(role, "other"); other.state.startEditing();
    assert.equal(other.state.editing.value, false);
    assert.match(await other.html(), /ebs.io\/artifacts/);
    assert.doesNotMatch(await other.html(), /common.edit/);
  }
});
test("save changes only annotations with preconditions, preserving unrelated changes", async () => {
  const view = setup(); view.edit();
  view.state.rows.value = view.state.rows.value.filter(row => row.key !== "remove");
  view.state.rows.value.find(row => row.key === "ebs.io/artifacts").value = "art-01";
  const value = "long text ".repeat(20) + "\nsecond line";
  view.state.rows.value.push({ key: "notes", value });
  await view.state.save();
  assert.equal(view.calls.length, 2);
  assert.equal(view.calls[1].options.method, "PATCH");
  assert.deepEqual(JSON.parse(view.calls[1].options.body), { metadata: { uid: "uid-a", resourceVersion: "2", annotations: { pool: "gating", remove: null, "ebs.io/artifacts": "art-01", notes: value } } });
  assert.equal(view.events[0][0], "saved");
});
test("conflicts, replacement and ownership changes preserve the draft without patching", async () => {
  for (const mutate of [v => { v.current.metadata.annotations.pool = "changed"; }, v => { v.current.metadata.uid = "new"; }, v => { v.current.metadata.labels[PROJECT_MEMBER_PREFIX + "owner"] = "builder"; }]) {
    const view = setup(); view.edit(); mutate(view); await view.state.save();
    assert.equal(view.calls.length, 1);
    assert.equal(view.state.errorKey.value, "errors.conflict");
    assert.equal(view.state.editing.value, true);
  }
});
test("request failure preserves the draft without retrying", async () => {
  const view = setup(); view.edit(); view.dependencies.failure = new Error("failed"); await view.state.save();
  assert.equal(view.calls.length, 2);
  assert.equal(view.state.editing.value, true);
  assert.equal(view.state.errorKey.value, "project.annotationsFailed");
});
test("reject invalid and duplicate keys; retain empty values and special property names", () => {
  for (const rows of [[{ key: "", value: "" }], [{ key: "bad/key/extra", value: "" }], [{ key: "a", value: "" }, { key: "a", value: "x" }]]) {
    assert.equal(helpers.projectAnnotationPatch({}, rows, {}).error, "project.invalidAnnotations");
  }
  const { annotations } = helpers.projectAnnotationPatch({}, [{ key: "constructor", value: "" }], {});
  assert.equal(Object.hasOwn(annotations, "constructor"), true);
  assert.equal(annotations.constructor, "");
});

test("artifact instance is read-only for ordinary owners but other annotations remain editable", async () => {
  const view = setup("user"); view.edit();
  const row = view.state.rows.value.find(row => row.key === "ebs.io/artifacts");
  assert.equal(view.state.artifactRowLocked(row), true);
  assert.match(await view.html(), /disabled/);
  await view.state.save();
  assert.equal(view.calls.length, 2);
  assert.deepEqual(JSON.parse(view.calls[1].options.body).metadata.annotations, { pool: "gating" });
  for (const rows of [[], [{key:"ebs.io/artifacts",value:"art-02"}], [{key:"renamed",value:"default"}]]) {
    assert.equal(helpers.projectAnnotationPatch({"ebs.io/artifacts":"default"}, rows, {"ebs.io/artifacts":"default"}, "user").error, "project.artifactsReadOnly");
  }
  assert.equal(helpers.projectAnnotationPatch({}, [{key:"ebs.io/artifacts",value:"art-01"}], {}, "user").error, "project.artifactsReadOnly");
  for (const role of ["ops", "admin"]) {
    const owner = setup(role); owner.state.startEditing();
    assert.equal(owner.state.artifactRowLocked(owner.state.rows.value[0]), false);
    assert.equal(helpers.projectAnnotationPatch({}, [{key:"ebs.io/artifacts",value:"art-01"}], {}, role).error, undefined);
  }
});
